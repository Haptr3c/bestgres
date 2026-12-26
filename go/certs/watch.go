package certs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"log"
	"os"
	"time"
)

// watchInterval must be short compared to SpreadTime
const watchInterval = 10 * time.Second

// Watch calls reload when one of the files changes, and again until that works. Start it before the
// server, or together with it, because changes from before that go unnoticed.
func Watch(ctx context.Context, files []string, reload func() error) {
	loaded := digest(files)
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		loaded = reloadIfChanged(files, loaded, reload)
	}
}

func reloadIfChanged(files []string, loaded []byte, reload func() error) []byte {
	current := digest(files)
	if bytes.Equal(current, loaded) {
		return loaded
	}
	if err := reload(); err != nil {
		log.Printf("Failed to load the new certificates, trying again: %v", err)
		return loaded
	}
	return current
}

func digest(files []string) []byte {
	hash := sha256.New()
	for _, name := range files {
		content, _ := os.ReadFile(name) // ca.crt can be missing
		sum := sha256.Sum256(content)
		hash.Write(sum[:])
	}
	return hash.Sum(nil)
}
