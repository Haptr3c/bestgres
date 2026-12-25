package job

import (
	"bestgres/api/v1"
	"bestgres/dbjob"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"
)

// showShards makes Citus list the shards of distributed tables like other tables
const showShards = "citus.override_table_visibility=off"

func vacuum(ctx context.Context, db database, spec dbjob.Spec) (*dbjob.Result, error) {
	options := spec.Vacuum
	if options == nil {
		options = &v1.VacuumSpec{}
	}
	databases, err := db.databases(ctx, options.Database, options.Tables, spec.DefaultDatabase)
	if err != nil {
		return nil, err
	}
	statement := vacuumStatement(options)
	// Every member of a sharded cluster vacuums its own shards
	db = db.with("citus.enable_ddl_propagation=off")
	count := 0
	for _, name := range databases {
		if len(options.Tables) == 0 {
			log.Printf("%s in database %s", statement, name)
			if _, err := db.in(name).query(ctx, statement); err != nil {
				return nil, fmt.Errorf("database %s: %w", name, err)
			}
			continue
		}
		for _, given := range options.Tables {
			tables, err := localTables(ctx, db.in(name), spec, given)
			if err != nil {
				return nil, err
			}
			for _, table := range tables {
				log.Printf("%s %s", statement, table)
				if _, err := db.in(name).query(ctx, statement+" "+table); err != nil {
					return nil, fmt.Errorf("%s: %w", table, err)
				}
				count++
			}
		}
	}
	if len(options.Tables) > 0 {
		return &dbjob.Result{Message: plural(count, "table") + " vacuumed"}, nil
	}
	return &dbjob.Result{Message: plural(len(databases), "database") + " vacuumed"}, nil
}

func vacuumStatement(options *v1.VacuumSpec) string {
	flags := []string{}
	if options.Full {
		flags = append(flags, "FULL")
	}
	if options.Freeze {
		flags = append(flags, "FREEZE")
	}
	if options.Analyze == nil || *options.Analyze {
		flags = append(flags, "ANALYZE")
	}
	if len(flags) == 0 {
		return "VACUUM"
	}
	return "VACUUM (" + strings.Join(flags, ", ") + ")"
}

// localTables finds a table by name. A distributed table stands for its shards on this member, which
// can be none.
func localTables(ctx context.Context, db database, spec dbjob.Spec, name string) ([]string, error) {
	db = db.with(showShards)
	found, err := db.lines(ctx, fmt.Sprintf(`
		SELECT format('%%I.%%I', nspname, relname) FROM pg_class c JOIN pg_namespace n ON n.oid = relnamespace
		 WHERE c.oid = to_regclass(%s) AND relkind IN ('r', 'm', 'p')`, quoteLiteral(name)))
	if err != nil {
		return nil, err
	}
	if len(found) == 0 {
		// Tables that are not managed by Citus only exist on the coordinator
		if spec.Sharded && !spec.Coordinator {
			return nil, nil
		}
		return nil, permanent("table %s does not exist in database %s", name, db.name)
	}
	if !spec.Sharded || db.name != spec.DefaultDatabase {
		return found, nil
	}
	distributed, err := db.lines(ctx, "SELECT 1 FROM pg_dist_partition WHERE logicalrelid = to_regclass("+quoteLiteral(name)+")")
	if err != nil || len(distributed) == 0 {
		return found, err
	}
	return db.lines(ctx, fmt.Sprintf(`
		SELECT format('%%I.%%I', nspname, relname)
		  FROM pg_dist_placement p JOIN pg_dist_shard s USING (shardid) JOIN pg_dist_local_group USING (groupid)
		  JOIN pg_class c ON c.oid = to_regclass(shard_name(logicalrelid, shardid))
		  JOIN pg_namespace n ON n.oid = relnamespace
		 WHERE logicalrelid = to_regclass(%s) ORDER BY shardid`, quoteLiteral(name)))
}

// repackCandidatesSQL lists the tables on this member, the largest last, and whether they have the
// kind of index that repacking needs. excluded is a condition for tables to leave out.
func repackCandidatesSQL(excluded string, builtin bool) string {
	usable := `EXISTS (SELECT 1 FROM pg_index i WHERE indrelid = c.oid AND indisunique AND indisvalid AND indpred IS NULL
                  AND indexprs IS NULL AND NOT EXISTS (
                      SELECT 1 FROM pg_attribute a WHERE attrelid = c.oid AND attnum = ANY (indkey::int2[]) AND NOT attnotnull))`
	if builtin {
		usable = `relpersistence = 'p' AND EXISTS (SELECT 1 FROM pg_index i WHERE indrelid = c.oid AND indisvalid AND indimmediate
                  AND (relreplident = 'd' AND indisprimary OR relreplident = 'i' AND indisreplident))`
	}
	return fmt.Sprintf(`
SELECT `+usable+`,
       format('%%I.%%I', nspname, relname)
  FROM pg_class c JOIN pg_namespace n ON n.oid = relnamespace
 WHERE relkind = 'r' AND relpersistence <> 't' AND nspname <> 'information_schema' AND nspname !~ '^pg_'
   AND NOT EXISTS (SELECT 1 FROM pg_depend WHERE classid = 'pg_class'::regclass AND objid = c.oid AND deptype = 'e')
   AND NOT (%s)
 ORDER BY pg_table_size(c.oid)`, excluded)
}

func repack(ctx context.Context, db database, spec dbjob.Spec) (*dbjob.Result, error) {
	options := spec.Repack
	if options == nil {
		options = &v1.RepackSpec{}
	}
	databases, err := db.databases(ctx, options.Database, options.Tables, spec.DefaultDatabase)
	if err != nil {
		return nil, err
	}
	// Since version 19, PostgreSQL does without the extension what pg_repack does
	version, err := db.query(ctx, "SELECT current_setting('server_version_num')::int >= 190000")
	if err != nil {
		return nil, err
	}
	builtin := version == "t"
	needs, repackDatabase := "a primary key or a unique index on columns that are not null", repackWithExtension
	if builtin {
		needs, repackDatabase = "a primary key or an index as replica identity", repackWithCommand
	}
	done, skipped := 0, []string{}
	for _, name := range databases {
		tables, unsuitable, err := repackTables(ctx, db.in(name), spec, options.Tables, builtin, needs)
		if err != nil {
			return nil, err
		}
		skipped = append(skipped, unsuitable...)
		if len(tables) == 0 {
			continue
		}
		count, err := repackDatabase(ctx, db.in(name), tables)
		done += count
		if err != nil {
			return nil, fmt.Errorf("%w (%s repacked before that)", err, plural(done, "table"))
		}
	}
	message := plural(done, "table") + " repacked"
	if len(skipped) > 0 {
		message += fmt.Sprintf(", %d skipped without %s: %s",
			len(skipped), needs, strings.Join(skipped, ", "))
	}
	return &dbjob.Result{Message: message}, nil
}

// repackTables returns the tables that can be repacked, and the ones that lack the index for it
func repackTables(ctx context.Context, db database, spec dbjob.Spec, given []string, builtin bool, needs string) (tables, unsuitable []string, err error) {
	excluded := "false"
	if spec.Sharded && db.name == spec.DefaultDatabase {
		// These are empty, the data is in the shards
		excluded = "c.oid IN (SELECT logicalrelid FROM pg_dist_partition)"
	}
	rows, err := db.with(showShards).lines(ctx, repackCandidatesSQL(excluded, builtin))
	if err != nil {
		return nil, nil, err
	}
	suitable := map[string]bool{}
	for _, row := range rows {
		usable, table, _ := strings.Cut(row, "|")
		suitable[table] = usable == "t"
		if usable == "t" {
			tables = append(tables, table)
		} else {
			unsuitable = append(unsuitable, table)
		}
	}
	if len(given) == 0 {
		return tables, unsuitable, nil
	}

	tables = nil
	for _, name := range given {
		local, err := localTables(ctx, db, spec, name)
		if err != nil {
			return nil, nil, err
		}
		for _, table := range local {
			if usable, known := suitable[table]; !known {
				return nil, nil, permanent("%s cannot be repacked, because it is not an ordinary table", table)
			} else if !usable {
				return nil, nil, permanent("%s needs %s", table, needs)
			}
			tables = append(tables, table)
		}
	}
	return tables, nil, nil
}

func repackWithCommand(ctx context.Context, db database, tables []string) (int, error) {
	// Give up on a table that is locked for long
	db = db.with("citus.enable_ddl_propagation=off", showShards, "lock_timeout=5min")
	for done, table := range tables {
		log.Printf("Repacking %s, %d of %d", table, done+1, len(tables))
		start := time.Now()
		if _, err := db.query(ctx, "REPACK (CONCURRENTLY, ANALYZE) "+table); err != nil {
			return done, fmt.Errorf("%s: %w", table, err)
		}
		log.Printf("Repacked %s in %s", table, time.Since(start).Round(time.Second))
	}
	return len(tables), nil
}

func repackWithExtension(ctx context.Context, db database, tables []string) (int, error) {
	db = db.with("citus.enable_ddl_propagation=off", showShards)
	// Dropping the extension also removes what an interrupted run left on the tables
	const drop = "DROP EXTENSION IF EXISTS pg_repack CASCADE"
	if _, err := db.query(ctx, drop+"; CREATE EXTENSION pg_repack"); err != nil {
		return 0, fmt.Errorf("installing pg_repack: %w", err)
	}
	defer db.cleanup(drop)

	for done, table := range tables {
		log.Printf("Repacking %s, %d of %d", table, done+1, len(tables))
		start := time.Now()
		var stderr strings.Builder
		// Give up on a table that is locked for long, and never end the sessions of others
		cmd := db.command(ctx, "pg_repack", "--dbname="+db.name, "--table="+table, "--wait-timeout=300", "--no-kill-backend")
		cmd.Stdout = os.Stdout
		cmd.Stderr = io.MultiWriter(os.Stderr, &stderr)
		if err := cmd.Run(); err != nil {
			return done, fmt.Errorf("%s: %w", table, commandError(ctx, "pg_repack", err, stderr.String()))
		}
		if strings.Contains(stderr.String(), "Skipping repack") {
			return done, fmt.Errorf("%s was locked by other sessions for too long", table)
		}
		log.Printf("Repacked %s in %s", table, time.Since(start).Round(time.Second))
	}
	return len(tables), nil
}
