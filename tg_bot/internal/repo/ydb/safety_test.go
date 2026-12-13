package ydb

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"tg_bot/internal/domain/entity"
	"tg_bot/internal/repo/ydb/logic"
)

func TestCredentialModes(t *testing.T) {
	for _, test := range []struct {
		dsn, auth string
		valid     bool
	}{
		{"grpc://localhost:2136/local", "anonymous", true},
		{"grpcs://db.invalid:2135/region/db", "metadata", true},
		{"grpcs://db.invalid:2135/region/db", "/unused/key.json", true},
		{"grpc://localhost:2136/local", "metadata", false},
		{"grpcs://db.invalid:2135/region/db", "anonymous", false},
		{"grpcs://db.invalid:2135/region/db", "", false},
		{"grpcs://user@db.invalid/region", "metadata", false},
		{"grpcs://db.invalid/region/db?x=1", "metadata", false},
		{"grpcs://db.invalid/region/%22", "metadata", false},
		{"grpcs://db.invalid/region/../db", "metadata", false},
	} {
		_, err := options(test.dsn, test.auth)
		if (err == nil) != test.valid {
			t.Errorf("%s unexpected auth validation", test.dsn)
		}
	}
}

func TestMetadataAllowList(t *testing.T) {
	const id = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	attrs := map[string]any{"text": "private", "user_id": 123, "source_ref": "chat:msg", "phone": "secret", "category": entity.Hall,
		"message_keys": []string{id, "invalid"}, "purpose": "memory", "ms": 17, "eligible_preferences": true}
	b := attributes(attrs)
	var parsed map[string]any
	must(t, json.Unmarshal(b, &parsed))
	twice := string(attributes(parsed))
	if twice != string(b) || strings.ContainsAny(twice, "\r\n") || len(parsed) != 5 || !strings.Contains(twice, id) || strings.Contains(twice, "invalid") {
		t.Fatal("metadata allow list or key round trip")
	}
}

func TestBindingAndDate(t *testing.T) {
	at := time.Date(2026, 1, 1, 22, 10, 0, 0, time.UTC)
	b, _ := exampleBooking(123, "one", at)
	b.Restaurant = "x'; SELECT 'must stay in parameter"
	p := bookingParams(&b)
	sql, _, err := p.compile("SELECT $restaurant_name;")
	must(t, err)
	if strings.Contains(sql, "must stay") || !strings.Contains(sql, "DECLARE $restaurant_name AS") {
		t.Fatal("unsafe parameter binding")
	}
	vec := []float32{-1.25, 0, .5}
	decoded, err := decode(encode(vec))
	must(t, err)
	if !slices.Equal(vec, decoded) {
		t.Fatal("embedding mismatch")
	}
	if _, err := decode([]byte{1, 2, 3}); err == nil {
		t.Fatal("truncated vector")
	}
	if _, _, err := (args{"bad": jsonParam(make(chan int))}).compile("SELECT $bad;"); err == nil {
		t.Fatal("invalid JSON became NULL")
	}
	if b.StartsAt.In(logic.Moscow).Day() != 3 {
		t.Fatal("date rollover fixture")
	}
}

func TestDiagnosticClassification(t *testing.T) {
	for _, s := range []string{"AccessDenied", "Failed: ACCESS_DENIED", "Permission denied", "access is denied"} {
		if !explicitDenial(s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"ABORTED", "table not found", "Failed to resolve path", "connection timeout"} {
		if explicitDenial(s) {
			t.Fatal(s)
		}
	}
}

func TestOnlyAdditiveSchema(t *testing.T) {
	for _, tdef := range schema {
		if !safeDDL("CREATE TABLE " + tdef.name + " (" + tdef.columns + ")") {
			t.Fatal(tdef.name)
		}
	}
	for _, sql := range []string{"ALTER TABLE bookings ADD COLUMN address Utf8", "ALTER TABLE preferences SET (TTL = Interval(\"PT0S\") ON purge_at)", "CREATE TABLE users (user_id Int64, PRIMARY KEY(user_id));"} {
		if !safeDDL(sql) {
			t.Fatalf("rejected migration: %s", sql)
		}
	}
	for _, sql := range []string{"DROP TABLE bookings", "ALTER TABLE users DrOp COLUMN name", "CREATE TABLE users (a Utf8); DROP TABLE users;", "ALTER TABLE /prod/users ADD COLUMN unsafe Bool", "ALTER TABLE users RENAME TO OLD", "PRAGMA TablePathPrefix='/';CREATE TABLE users (id Int64)"} {
		if safeDDL(sql) {
			t.Fatalf("unsafe migration accepted: %s", sql)
		}
	}
}
