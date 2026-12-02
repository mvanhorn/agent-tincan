package store

import (
	"database/sql"
	"reflect"
	"testing"
)

func TestOpenTestFixtureMatchesOpenAndIsIsolated(t *testing.T) {
	normal, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer normal.Close()
	a, err := OpenTestFixture()
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	b, err := OpenTestFixture()
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	inspect := func(db *sql.DB) map[string]string {
		t.Helper()
		state := map[string]string{}
		rows, err := db.Query("SELECT type, name, COALESCE(sql, '') FROM sqlite_schema")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		for rows.Next() {
			var kind, name, ddl string
			if err := rows.Scan(&kind, &name, &ddl); err != nil {
				t.Fatal(err)
			}
			state[kind+"/"+name] = ddl
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, pragma := range []string{"journal_mode", "busy_timeout", "foreign_keys", "synchronous"} {
			var value string
			if err := db.QueryRow("PRAGMA " + pragma).Scan(&value); err != nil {
				t.Fatal(err)
			}
			state[pragma] = value
		}
		return state
	}
	want := inspect(normal.DB())
	if !reflect.DeepEqual(inspect(a.DB()), want) || !reflect.DeepEqual(inspect(b.DB()), want) {
		t.Fatal("restored schema or pragmas differ")
	}
	if _, err := a.DB().Exec("CREATE TABLE fixture_marker(id INT)"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(inspect(b.DB()), want) {
		t.Fatal("snapshot fixtures share mutable state")
	}
	if a.Path() != normal.Path() || b.Path() != normal.Path() {
		t.Fatal("restored database unexpectedly has a filesystem path")
	}
}
