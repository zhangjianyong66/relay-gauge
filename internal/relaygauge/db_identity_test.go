package relaygauge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupRequiresExpectedDatabase(t *testing.T) {
	for _, tc := range []struct {
		name, target, reason string
	}{
		{"legacy configuration", "", "expected_target"},
		{"incomplete target", `,"expected_target":{"database_id":"00000000000000000000000000000000"}`, "expected_target"},
		{"invalid identity", `,"expected_target":{"server_uuid":"server","database":"db","account":"user@localhost","database_id":"example"}`, "database_id"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			data := `{"unix_socket":"/missing.sock","database":"db","user":"user","password":"private"` + tc.target + "}"
			if err := os.WriteFile(filepath.Join(dir, "mysql.json"), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
			err := Run("", dir, false, false, false)
			if err == nil || !strings.Contains(err.Error(), tc.reason) || strings.Contains(err.Error(), "private") {
				t.Fatalf("expected diagnostic for %s, got %v", tc.reason, err)
			}
		})
	}
}

func TestDatabaseGrantPrivileges(t *testing.T) {
	grants := []string{
		"GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, REFERENCES ON `relaygauge\\\\_database`.* TO `relaygauge_user`@`localhost`",
		"GRANT DROP ON `relaygauge_database`.`proxy_speed_results` TO `relaygauge_user`@`localhost`",
		"GRANT ALL PRIVILEGES ON `other_database`.* TO `relaygauge_user`@`localhost`",
	}
	got := databaseGrantPrivileges(grants, "relaygauge_database")
	for _, privilege := range requiredDatabasePrivileges {
		if !got[privilege] {
			t.Errorf("database grant omitted %s", privilege)
		}
	}
	if got["DROP"] {
		t.Fatal("table or unrelated database grants counted as database-wide privileges")
	}
	if got := databaseGrantPrivileges(grants[:1], "relaygauge_databas"); len(got) != 0 {
		t.Fatalf("grant for a different database matched: %v", got)
	}
}

func mysqlGrantSchemaIdentifier(database string) string {
	return strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_", "`", "``").Replace(database)
}
