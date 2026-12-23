package client

import (
	"testing"
)

func TestMaskEmail(t *testing.T) {
	for in, want := range map[string]string{
		"Alex.Chen@gmail.com": "a***n@gmail.com", "ab@gmail.com": "a***@gmail.com", "a@gmail.com": "a***@gmail.com",
		"alex@example.com": "a***x@e***.com", "alex@mail.corp.example.co.uk": "a***x@m***.uk", "李雷雷@例子.中国": "李***雷@例***.中国",
		"": "***", "nobody": "***", "@x.com": "***", "x@": "***",
	} {
		if got := MaskEmail(in); got != want {
			t.Errorf("%q -> %q, want %q", in, got, want)
		}
	}
	a, b := &Config{Salt: []byte("one")}, &Config{Salt: []byte("two")}
	if a.AccountKey("X@gmail.com ") != a.AccountKey("x@gmail.com") || a.AccountKey("x@gmail.com") == b.AccountKey("x@gmail.com") {
		t.Error("account key must ignore case and depend on the salt")
	}
}

func TestLedgerOfTheFirstVersion(t *testing.T) {
	t.Setenv("AGY_METER_HOME", t.TempDir())
	q, err := OpenQueue()
	if err != nil {
		t.Fatal(err)
	}
	q.db.Exec(`DROP TABLE signins; CREATE TABLE logins(ts INTEGER PRIMARY KEY, key TEXT NOT NULL, email TEXT NOT NULL, plan TEXT NOT NULL);
		INSERT INTO logins VALUES(5,'k1','a***a@gmail.com',''),(9,'k2','b***b@gmail.com','pro')`)
	q.Close()
	for range 2 {
		if q, err = OpenQueue(); err != nil {
			t.Fatal(err)
		}
		l, _ := q.lastLogin("")
		at, _ := q.loginAt("")
		if l != (login{9, "k2", "b***b@gmail.com", "pro"}) || at(7) != "k1" {
			t.Errorf("%+v %q", l, at(7))
		}
		q.Close()
	}
}
