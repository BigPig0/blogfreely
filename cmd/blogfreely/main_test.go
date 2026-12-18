package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCheckPromoteRole(t *testing.T) {
	cases := []struct {
		role  string
		force bool
		ok    bool
	}{
		{"standby", false, true},
		{"standby", true, true},
		{"primary", true, true},
		{"primary", false, false},
		{"", false, false},
	}
	for _, tc := range cases {
		err := checkPromoteRole(tc.role, tc.force)
		if tc.ok && err != nil {
			t.Errorf("role %q force %v: %v", tc.role, tc.force, err)
		}
		if !tc.ok && err == nil {
			t.Errorf("role %q force %v: expected an error", tc.role, tc.force)
		}
	}
}

func TestReadRemoteSyncConfig(t *testing.T) {
	dir := t.TempDir()
	url, token, err := readRemoteSyncConfig(dir)
	if err != nil || url != "" || token != "" {
		t.Fatalf("missing file => %q %q %v", url, token, err)
	}
	data := []byte(`{"remote_url":"https://example.test","remote_token":"secret"}`)
	if err := os.WriteFile(filepath.Join(dir, "sync-config.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	url, token, err = readRemoteSyncConfig(dir)
	if err != nil || url != "https://example.test" || token != "secret" {
		t.Fatalf("sync config => %q %q %v", url, token, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sync-config.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := readRemoteSyncConfig(dir); err == nil {
		t.Fatal("broken sync-config.json did not return an error")
	}
}
