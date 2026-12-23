package server

import (
	"database/sql"
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
)

func TestDatabaseOfTheFirstVersions(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, "agy-meter.db")))
	if err != nil {
		t.Fatal(err)
	}
	before, _, _ := strings.Cut(schema, "CREATE TABLE IF NOT EXISTS usage(")
	_, after, _ := strings.Cut(schema, "PRIMARY KEY(user_id, id)) WITHOUT ROWID;\n")
	if _, err := db.Exec(before + `
CREATE TABLE IF NOT EXISTS usage(t INTEGER NOT NULL, device_id INTEGER NOT NULL REFERENCES devices(id) ON DELETE CASCADE, account_id INTEGER NOT NULL,
  model TEXT NOT NULL, tier INTEGER NOT NULL, calls INTEGER NOT NULL, input INTEGER NOT NULL, cache_read INTEGER NOT NULL, cache_write INTEGER NOT NULL,
  output INTEGER NOT NULL, thinking INTEGER NOT NULL, PRIMARY KEY(t, device_id, account_id, model, tier)) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS usage_device ON usage(device_id);
CREATE TABLE IF NOT EXISTS seen(user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE, id BLOB NOT NULL, PRIMARY KEY(user_id, id)) WITHOUT ROWID;
` + after + `
INSERT INTO groups(name) VALUES('g');
INSERT INTO users(username,admin,group_id,salt,created_at) VALUES('boss',1,1,x'00',0);
INSERT INTO devices(user_id,name,os,arch,created_at) VALUES(1,'pc','linux','amd64',0);
INSERT INTO usage VALUES(300,1,0,'m',0,2,30,4,5,60,7),(600,1,0,'m',0,1,1,1,1,1,1);
INSERT INTO seen VALUES(1,x'01');
PRAGMA user_version = 1;`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for range 2 { // the second start finds it upgraded
		s, err := Open(Config{Data: dir, Log: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		var version, rows, input, thinking, app, seen, fk int
		s.db.QueryRow(`PRAGMA user_version`).Scan(&version)
		s.db.QueryRow(`SELECT count(*),sum(input),sum(thinking),max(app) FROM usage`).Scan(&rows, &input, &thinking, &app)
		s.db.QueryRow(`SELECT count(*) FROM seen WHERE app=0`).Scan(&seen)
		s.db.QueryRow(`SELECT count(*) FROM pragma_index_list('usage') WHERE name='usage_device'`).Scan(&fk)
		if version != len(migrations)+1 || rows != 2 || input != 31 || thinking != 8 || app != 0 || seen != 1 || fk != 1 {
			t.Error(version, rows, input, thinking, app, seen, fk)
		}
		s.Close()
	}
}
