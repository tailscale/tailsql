// Copyright (c) Tailscale Inc & contributors
// SPDX-License-Identifier: BSD-3-Clause

package tailsql

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/tailscale/tailsql/authorizer"
	"tailscale.com/client/tailscale/apitype"
	"tailscale.com/tailcfg"
)

// Interface satisfaction checks.
var (
	_ Queryable = sqlDB{}
	_ RowSet    = (*sql.Rows)(nil)
)

func TestCheckQuerySyntax(t *testing.T) {
	tests := []struct {
		query string
		ok    bool
	}{
		{"", true},
		{"  ", true},

		// Basic disallowed stuff.
		{`ATTACH DATABASE "foo" AS bar;`, false},
		{`DETACH DATABASE bar;`, false},
		{`VACUUM`, false},
		{`VACUUM INTO '/dev/null';`, false},

		// Things that should not be disallowed despite looking sus.
		{`SELECT 'ATTACH DATABASE "foo" AS bar;' FROM hell;`, true},
		{`-- attach database not really
        select * from a join b using (uid); -- ok  `, true},
		{`-- vacuum into 'hell'`, true},

		// Things that should be disallowed despite being sneaky.
		{` -- hide me
        attach -- blah blah
          database "bad" -- you can't see me
        as demon_spawn;`, false},

		// Block comments must not hide a statement, and an unterminated
		// comment or quote must not discard the rest of the input.
		{`/* " */ ATTACH DATABASE 'file:x.db' AS x /* " */`, false},
		{`/* ' */ VACUUM INTO '/tmp/x' /* ' */`, false},
		{`SELECT 1 /* hidden " */ ; attach database 'x' as y; -- " */`, false},
		{`/* unterminated vacuum into 'x'`, false},
		{`SELECT "unterminated ; ATTACH DATABASE 'x' AS y`, false},
		{"select `unterminated ; attach database 'x' as y", false},

		// Block comments are otherwise fine.
		{`select 1 /* attach database not really */`, true},
		{`/* vacuum */ select 1`, true},

		// A quote inside a bracketed identifier must not hide a statement.
		{`SELECT [a'b]; ATTACH DATABASE 'x' AS y`, false},
		{`SELECT [a"b]; DETACH DATABASE y`, false},
		{"SELECT [a`b]; VACUUM INTO '/tmp/x'", false},
		{`SELECT [unterminated ; ATTACH DATABASE 'x' AS y`, false},

		// Bracketed identifiers are otherwise fine.
		{`SELECT [attach database], [vacuum] FROM t`, true},
	}
	for _, tc := range tests {
		err := checkQuerySyntax(tc.query)
		if tc.ok && err != nil {
			t.Errorf("Query %q: unexpected error: %v", tc.query, err)
		} else if !tc.ok && err == nil {
			t.Errorf("Query %q: unexpectedly passed", tc.query)
		}
	}
}

// TestOpenQuerySource checks the engine-level restrictions on SQLite
// connections opened for user queries.
func TestOpenQuerySource(t *testing.T) {
	dbURL, rw := mustOpenSQLite(t)

	tests := []struct {
		name  string
		query string
		ok    bool
	}{
		{"select", "SELECT * FROM users", true},
		{"attach", "ATTACH DATABASE '/dev/null' AS x", false},
		{"detach", "ATTACH DATABASE '/dev/null' AS x; DETACH DATABASE x", false},
		{"insert", "INSERT INTO misc VALUES ('nope')", false},
		{"vacuum", "VACUUM", false},
		{"vacuum_into", "VACUUM INTO '" + filepath.Join(t.TempDir(), "out.db") + "'", false},
		{"create_temp", "CREATE TEMP TABLE t (x)", false},
		{"pragma_write", "PRAGMA journal_mode = OFF", false},
		{"pragma_read", "PRAGMA table_info(users)", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, err := openQuerySource(sqliteDriver, dbURL)
			if err != nil {
				t.Fatalf("openQuerySource: %v", err)
			}
			t.Cleanup(func() { db.Close() })

			_, err = db.Exec(tc.query)
			if tc.ok && err != nil {
				t.Errorf("query %q: unexpected error: %v", tc.query, err)
			} else if !tc.ok && err == nil {
				t.Errorf("query %q: unexpectedly succeeded", tc.query)
			}
		})
	}

	// The restriction must win over a _query_only value already in the DSN.
	db, err := openQuerySource(sqliteDriver, dbURL+"?_query_only=0")
	if err != nil {
		t.Fatalf("openQuerySource: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec("INSERT INTO misc VALUES ('nope')"); err == nil {
		t.Errorf("write with _query_only=0 in DSN: unexpectedly succeeded")
	}

	// The unrestricted connection used for the query log must still write.
	if _, err := rw.Exec("INSERT INTO misc VALUES ('logged')"); err != nil {
		t.Errorf("unrestricted write: unexpected error: %v", err)
	}
}

// mustOpenSQLite creates a test SQLite database and returns its URL along
// with an unrestricted read-write handle.
func mustOpenSQLite(t *testing.T) (url string, _ *sql.DB) {
	t.Helper()
	url = "file:" + filepath.Join(t.TempDir(), "test.db")
	db, err := openAndPing(sqliteDriver, url)
	if err != nil {
		t.Fatalf("Open database: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE users (name TEXT);
		CREATE TABLE misc (x);
		INSERT INTO users VALUES ('alice')`); err != nil {
		t.Fatalf("Initialize database: %v", err)
	}
	return url, db
}

// TestLocalState checks that the read-only handle of a local state database
// serves queries and rejects everything openQuerySource forbids.
func TestLocalState(t *testing.T) {
	st, err := newLocalState(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("newLocalState: %v", err)
	}
	t.Cleanup(func() {
		st.ro.Close()
		st.rw.Close()
	})

	ctx := t.Context()
	if err := st.LogQuery(ctx, "alice", Query{Source: "db", Query: "select 1"}, 0); err != nil {
		t.Fatalf("LogQuery: %v", err)
	}
	rows, err := st.Query(ctx, "SELECT * FROM query_log")
	if err != nil {
		t.Errorf("query query_log: unexpected error: %v", err)
	} else {
		rows.Close()
	}

	for _, query := range []string{
		"INSERT INTO raw_query_log (author) VALUES ('nope')",
		"ATTACH ':memory:' AS x",
		"VACUUM INTO '" + filepath.Join(t.TempDir(), "out.db") + "'",
		"PRAGMA journal_mode = DELETE",
	} {
		if _, err := st.Query(ctx, query); err == nil {
			t.Errorf("query %q: unexpectedly succeeded", query)
		}
	}
}

func TestOptions(t *testing.T) {
	data, err := os.ReadFile("testdata/config.hujson")
	if err != nil {
		t.Fatalf("Read config: %v", err)
	}
	var opts Options
	if err := UnmarshalOptions(data, &opts); err != nil {
		t.Fatalf("Parse config: %v", err)
	}
	want := Options{
		Hostname: "tailsql-test",
		Sources: []DBSpec{{
			Source: "test1",
			Label:  "Test DB 1",
			Driver: "sqlite",
			URL:    "file::memory:",
		}, {
			Source:  "test2",
			Label:   "Test DB 2",
			Driver:  "sqlite",
			KeyFile: "testdata/fake-test.key",
		}},
		UILinks: []UILink{
			{Anchor: "foo", URL: "http://foo"},
			{Anchor: "bar", URL: "http://bar"},
		},
	}
	if diff := cmp.Diff(want, opts); diff != "" {
		t.Errorf("Parsed options (-want, +got)\n%s", diff)
	}
	opts.Authorize = authorizer.ACLGrants(nil)

	// Test that we can populate options from the config.
	t.Run("Options", func(t *testing.T) {
		dbs, err := opts.openSources(context.Background(), nil)
		if err != nil {
			t.Fatalf("Options: unexpected error: %v", err)
		}

		// The handles should be equinumerous and in the same order as the config.
		for i, u := range dbs {
			h := u.Get()
			if got, want := h.Source(), opts.Sources[i].Source; got != want {
				t.Errorf("Database %d: got src %q, want %q", i+1, got, want)
			}
			h.close()
		}
	})

	// Test that the authorizer works.
	t.Run("Authorize", func(t *testing.T) {
		const tailsqlCap = "tailscale.com/cap/tailsql"

		admin := &apitype.WhoIsResponse{
			Node: new(tailcfg.Node), // must be non-nil in a valid response
			UserProfile: &tailcfg.UserProfile{
				ID:          12345,
				LoginName:   "admin@example.com",
				DisplayName: "A. D. Ministratrix",
			},
			CapMap: tailcfg.PeerCapMap{
				tailsqlCap: []tailcfg.RawMessage{
					`{"src":["test1","test2"]}`,
				},
			},
		}
		hoiPolloi := &apitype.WhoIsResponse{
			Node: new(tailcfg.Node), // must be non-nil in a valid response
			UserProfile: &tailcfg.UserProfile{
				ID:          67890,
				LoginName:   "pian@example.com",
				DisplayName: "P. Ian McWhorker",
			},
			CapMap: tailcfg.PeerCapMap{
				tailsqlCap: []tailcfg.RawMessage{
					`{"src":["test2"]}`,
				},
			},
		}
		auth := opts.authorize()

		// test1 has access only to admin.
		if err := auth("test1", admin); err != nil {
			t.Errorf("Authorize admin for test1 failed: %v", err)
		}
		if err := auth("test1", hoiPolloi); err == nil {
			t.Error("Authorize other for test1 should not have succeeded")
		}

		// test2 has acces to any user.
		if err := auth("test2", admin); err != nil {
			t.Errorf("Authorize admin for test2 failed: %v", err)
		}
		if err := auth("test2", hoiPolloi); err != nil {
			t.Errorf("Authorize other for test2 failed: %v", err)
		}
	})
}
