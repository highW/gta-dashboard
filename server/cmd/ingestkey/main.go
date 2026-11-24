// ingestkey prints a game server's ingest key, or rotates it.
//
// Run from the server folder (it reads server/.env):
//
//	go run ./cmd/ingestkey -server 1           print server 1's current key
//	go run ./cmd/ingestkey -server 1 -rotate   give server 1 a new key; the old one stops working at once
//	go run ./cmd/ingestkey -server 1 -version 1   no database needed (Docker Compose)
//
// Under Docker Compose the database isn't reachable from your PC, so use
// -version with the server's key version (1 until the key is rotated). See it
// with: docker compose exec mysql mysql -uroot -p -e "SELECT id, ingest_key_version FROM dashboard.servers"
//
// The key is never stored: the API derives it from INGEST_MASTER_KEY and the
// server's key version. This tool does the same calculation, so it needs the
// same INGEST_MASTER_KEY as the API and read access to the database.
//
// Treat the printed key like a password: put it in the game server's config,
// never in a repository.
package main

import (
	"database/sql"
	"flag"
	"fmt"
	"log"
	"os"

	"dashboard-server/ingestsig"

	_ "github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
)

func main() {
	serverID := flag.Int("server", 0, "the dashboard's id for the game server (servers.id)")
	rotate := flag.Bool("rotate", false, "issue a new key and cancel the old one")
	keyVersion := flag.Int("version", 0, "the server's key version; skips the database (for Docker Compose)")
	flag.Parse()
	log.SetFlags(0)

	if *serverID <= 0 {
		log.Fatal("usage: go run ./cmd/ingestkey -server <id> [-rotate]")
	}
	godotenv.Load()

	master := os.Getenv("INGEST_MASTER_KEY")
	if len(master) < ingestsig.MinMasterKeyLength {
		log.Fatalf("INGEST_MASTER_KEY must be set in server/.env and be at least %d characters (openssl rand -hex 32)", ingestsig.MinMasterKeyLength)
	}
	if *keyVersion > 0 {
		if *rotate {
			log.Fatal("-rotate needs the database; without it, bump servers.ingest_key_version by hand and use -version with the new number")
		}
		fmt.Fprintf(os.Stderr, "server %d, key version %d (not checked against the database)\n", *serverID, *keyVersion)
		fmt.Println(ingestsig.DeriveKey(master, *serverID, *keyVersion))
		return
	}

	dsn := os.Getenv("MYSQL_DSN")
	if dsn == "" {
		log.Fatal("MYSQL_DSN is not set in server/.env")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if *rotate {
		res, err := db.Exec(`UPDATE servers SET ingest_key_version = ingest_key_version + 1 WHERE id = ?`, *serverID)
		if err != nil {
			log.Fatalf("rotate: %v", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			log.Fatalf("there is no server with id %d", *serverID)
		}
	}

	var name, status string
	var version int
	err = db.QueryRow(`SELECT name, status, ingest_key_version FROM servers WHERE id = ?`, *serverID).Scan(&name, &status, &version)
	if err == sql.ErrNoRows {
		log.Fatalf("there is no server with id %d", *serverID)
	}
	if err != nil {
		log.Fatalf("read server: %v (has migration 006 been run?)", err)
	}

	fmt.Fprintf(os.Stderr, "server %d (%s), status %s, key version %d\n", *serverID, name, status, version)
	if *rotate {
		fmt.Fprintln(os.Stderr, "rotated: the previous key no longer works")
	}
	if status != "active" {
		fmt.Fprintln(os.Stderr, "warning: this server is not active, so its events will be refused (403)")
	}
	// The key alone on stdout, so it can be piped or captured.
	fmt.Println(ingestsig.DeriveKey(master, *serverID, version))
}
