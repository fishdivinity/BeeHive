package etl

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunRejectsPostgreSQLSources(t *testing.T) {
	root := t.TempDir()
	dataDir := filepath.Join(root, "pgdata")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "PG_VERSION"), []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	sqlDump := filepath.Join(root, "dump.sql")
	if err := os.WriteFile(sqlDump, []byte("--\n-- PostgreSQL database dump\n--\nSET statement_timeout = 0;\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	customDump := filepath.Join(root, "dump.pgdmp")
	if err := os.WriteFile(customDump, []byte("PGDMP\x0e\x00\x00\x00"), 0o600); err != nil {
		t.Fatal(err)
	}
	dumpDir := filepath.Join(root, "pgdump")
	if err := os.MkdirAll(dumpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dumpDir, "toc.dat"), []byte("PGDMP\x0e\x00\x00\x00"), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		from string
		kind string
	}{
		{"postgres dsn", "postgres://user:secret@db.internal/beecount", "连接串"},
		{"postgresql dsn", "postgresql://user:secret@db.internal/beecount", "连接串"},
		{"sqlalchemy psycopg dsn", "postgresql+psycopg://user:secret@db.internal/beecount", "连接串"},
		{"uppercase dsn", "POSTGRESQL://user:secret@db.internal/beecount", "连接串"},
		{"data directory", dataDir, "数据目录"},
		{"sql dump", sqlDump, "备份文件"},
		{"custom dump", customDump, "备份文件"},
		{"dump directory", dumpDir, "备份目录"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			to := filepath.Join(t.TempDir(), "out.db")
			res, err := Run(context.Background(), Options{From: tc.from, To: to})
			if err == nil {
				t.Fatalf("Run accepted PostgreSQL source %q", tc.from)
			}
			if res == nil || res.OK {
				t.Fatalf("result = %#v, want failed result", res)
			}
			msg := err.Error()
			for _, want := range []string{
				"检测到 PostgreSQL 源（" + tc.kind + "）",
				"只支持从 SQLite 源迁移",
				"不会搬运数据",
				"保留源 PostgreSQL 数据",
				"单用户自用",
				"移动端同步",
				"多用户",
				"仅存于旧服务器",
			} {
				if !strings.Contains(msg, want) {
					t.Errorf("error content missing %q: %s", want, msg)
				}
			}
			if strings.Contains(msg, "secret") || strings.Contains(msg, "db.internal") {
				t.Fatalf("error leaked connection details: %s", msg)
			}
			if res.Error != msg {
				t.Fatalf("result.Error = %q, want %q", res.Error, msg)
			}
			if _, statErr := os.Stat(to); !os.IsNotExist(statErr) {
				t.Fatalf("target created before rejection: %v", statErr)
			}
		})
	}
}

func TestRejectPostgreSQLSourceIgnoresSQLiteFixture(t *testing.T) {
	if err := rejectPostgreSQLSource(fixturePath(t)); err != nil {
		t.Fatalf("SQLite fixture was misdetected: %v", err)
	}
}
