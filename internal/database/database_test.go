package database

import (
	"path/filepath"
	"testing"
	"time"
)

func TestOpen_InMemory(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error: %v", err)
	}
	defer db.Close()

	// Verify all expected tables exist.
	tables := []string{
		"stats_history",
		"domain_groups",
		"domain_entries",
		"routing_rules",
		"routing_rule_source_cidrs",
		"routing_rule_excluded_source_cidrs",
		"routing_rule_source_interfaces",
		"routing_rule_source_macs",
		"routing_rule_excluded_source_macs",
		"routing_rule_destination_cidrs",
		"routing_rule_excluded_destination_cidrs",
		"routing_rule_ports",
		"routing_rule_excluded_ports",
		"routing_rule_asns",
		"routing_rule_excluded_asns",
		"routing_rule_domains",
		"routing_rule_selector_lines",
		"resolver_cache",
		"resolver_runs",
		"prewarm_runs",
		"prewarm_cache",
	}
	for _, table := range tables {
		var name string
		err := db.QueryRow(
			"SELECT name FROM sqlite_master WHERE type='table' AND name=?", table,
		).Scan(&name)
		if err != nil {
			t.Errorf("table %q not found: %v", table, err)
		}
	}

	var excludeMulticastCol string
	if err := db.QueryRow(`
		SELECT name
		FROM pragma_table_info('routing_rules')
		WHERE name = 'exclude_multicast'
	`).Scan(&excludeMulticastCol); err != nil {
		t.Fatalf("routing_rules.exclude_multicast column missing: %v", err)
	}
}

func TestMigrate_Idempotent(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Running migrate a second time must not error.
	if err := migrate(db); err != nil {
		t.Fatalf("second migrate failed: %v", err)
	}
}

func TestOpen_ForeignKeys(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Insert a domain_group first.
	res, err := db.Exec("INSERT INTO domain_groups (name, egress_vpn) VALUES ('test', 'vpn0')")
	if err != nil {
		t.Fatalf("insert group: %v", err)
	}
	groupID, _ := res.LastInsertId()

	// Insert a domain entry referencing the group.
	if _, err := db.Exec("INSERT INTO domain_entries (group_id, domain) VALUES (?, 'example.com')", groupID); err != nil {
		t.Fatalf("insert entry: %v", err)
	}

	// Deleting the group should cascade-delete the entry.
	if _, err := db.Exec("DELETE FROM domain_groups WHERE id=?", groupID); err != nil {
		t.Fatalf("delete group: %v", err)
	}

	var count int
	db.QueryRow("SELECT COUNT(*) FROM domain_entries WHERE group_id=?", groupID).Scan(&count)
	if count != 0 {
		t.Errorf("expected cascade delete, got %d orphan entries", count)
	}
}

func TestCleanup_RemovesRowsOlderThanSevenDays(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	now := time.Unix(1_700_000_000, 0)
	oldTs := now.Add(-8 * 24 * time.Hour).Unix()
	recentTs := now.Add(-2 * 24 * time.Hour).Unix()

	if _, err := db.Exec(`
		INSERT INTO stats_history (interface, timestamp, rx_bytes, tx_bytes)
		VALUES ('WAN', ?, 100, 100), ('WAN', ?, 200, 200)
	`, oldTs, recentTs); err != nil {
		t.Fatalf("seed stats_history: %v", err)
	}

	if err := cleanupBefore(db, now); err != nil {
		t.Fatalf("cleanupBefore: %v", err)
	}

	var count int
	if err := db.QueryRow(`SELECT COUNT(*) FROM stats_history`).Scan(&count); err != nil {
		t.Fatalf("count stats_history: %v", err)
	}
	if count != 1 {
		t.Fatalf("expected 1 remaining row after cleanup, got %d", count)
	}

	var ts int64
	if err := db.QueryRow(`SELECT timestamp FROM stats_history LIMIT 1`).Scan(&ts); err != nil {
		t.Fatalf("select remaining row: %v", err)
	}
	if ts != recentTs {
		t.Fatalf("expected recent row to remain (%d), got %d", recentTs, ts)
	}
}

// Upgrading an existing install must add the remote list tables without
// touching the data already in the database.
func TestMigrateAddsRemoteListTablesToExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO domain_groups (name, egress_vpn) VALUES ('Existing', 'wg0')`); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	// Simulate a database created before this feature existed.
	for _, table := range []string{"routing_rule_remote_lists", "remote_list_entries", "remote_lists"} {
		if _, err := db.Exec("DROP TABLE " + table); err != nil {
			t.Fatalf("drop %s: %v", table, err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	upgraded, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer upgraded.Close()

	for _, table := range []string{"remote_lists", "remote_list_entries", "routing_rule_remote_lists"} {
		var name string
		row := upgraded.QueryRow(`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table)
		if err := row.Scan(&name); err != nil {
			t.Fatalf("table %s was not created on upgrade: %v", table, err)
		}
	}
	var groups int
	if err := upgraded.QueryRow(`SELECT COUNT(*) FROM domain_groups`).Scan(&groups); err != nil {
		t.Fatalf("count groups: %v", err)
	}
	if groups != 1 {
		t.Fatalf("upgrade lost existing data: %d groups", groups)
	}
}

func TestMigrateKeepsLegacyGroupsEnabled(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec("ALTER TABLE domain_groups DROP COLUMN enabled; INSERT INTO domain_groups (name) VALUES ('legacy')"); err != nil {
		t.Fatal(err)
	}
	if err := migrate(db); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	if err := db.QueryRow("SELECT enabled FROM domain_groups WHERE name = 'legacy'").Scan(&enabled); err != nil || !enabled {
		t.Fatalf("legacy group must be enabled: enabled=%t err=%v", enabled, err)
	}
}
