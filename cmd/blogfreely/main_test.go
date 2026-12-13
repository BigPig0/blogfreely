package main

import "testing"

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
