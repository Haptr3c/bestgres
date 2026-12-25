CREATE EXTENSION vector;
SELECT 'pgvector ' || extversion FROM pg_extension WHERE extname = 'vector';
CREATE TABLE items (id int PRIMARY KEY, embedding vector(3));
INSERT INTO items SELECT i, ARRAY[i, i % 7, i % 13]::vector FROM generate_series(1, 1000) i;
CREATE INDEX ON items USING hnsw (embedding vector_l2_ops);
CREATE INDEX ON items USING ivfflat (embedding vector_cosine_ops) WITH (lists = 10);
SET enable_seqscan = off;
SELECT CASE WHEN (SELECT id FROM items ORDER BY embedding <-> '[500, 3, 6]' LIMIT 1) = 500 THEN 'ok' ELSE 'wrong neighbour' END;
