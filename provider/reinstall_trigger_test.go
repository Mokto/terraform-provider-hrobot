package provider

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/types"
)

// versionChangedFor mirrors the guard in Update that decides whether an apply
// wipes and reinstalls the machine. It used to read "version is set" rather
// than "version changed", so any unrelated attribute edit (a label, a taint,
// k3s_version) reinstalled every node that had a version. Keep it honest.
func versionChangedFor(planVersion, stateVersion types.Int64) bool {
	return !planVersion.IsNull() && !planVersion.IsUnknown() &&
		(stateVersion.IsNull() || planVersion.ValueInt64() != stateVersion.ValueInt64())
}

func TestVersionChangedGuard(t *testing.T) {
	cases := []struct {
		name        string
		plan, state types.Int64
		want        bool
	}{
		{"unchanged version does not reinstall", types.Int64Value(3), types.Int64Value(3), false},
		{"bumped version reinstalls", types.Int64Value(4), types.Int64Value(3), true},
		{"first version on an adopted node reinstalls", types.Int64Value(1), types.Int64Null(), true},
		{"no version set never reinstalls", types.Int64Null(), types.Int64Value(3), false},
		{"unknown version never reinstalls", types.Int64Unknown(), types.Int64Value(3), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := versionChangedFor(c.plan, c.state); got != c.want {
				t.Fatalf("versionChangedFor(plan=%v, state=%v) = %v, want %v", c.plan, c.state, got, c.want)
			}
		})
	}
}

// The k3s install line must carry INSTALL_K3S_VERSION only when pinned, and the
// pin must land before the piped shell reads it.
func TestK3SVersionPinning(t *testing.T) {
	base := configurationModel{
		K3SToken: types.StringValue("tok"),
		K3SURL:   types.StringValue("https://10.0.0.120:6443"),
	}

	pinned := base
	pinned.K3SVersion = types.StringValue("v1.33.6+k3s1")
	got := buildK3SScript(pinned, t.Context())
	if !contains(got, `INSTALL_K3S_VERSION="v1.33.6+k3s1" K3S_URL=`) {
		t.Fatalf("pinned version missing or misplaced in script:\n%s", got)
	}

	unpinned := base
	unpinned.K3SVersion = types.StringNull()
	if got := buildK3SScript(unpinned, t.Context()); contains(got, "INSTALL_K3S_VERSION") {
		t.Fatalf("unpinned config should not set INSTALL_K3S_VERSION:\n%s", got)
	}
}

func contains(haystack, needle string) bool {
	return len(haystack) >= len(needle) && (func() bool {
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if haystack[i:i+len(needle)] == needle {
				return true
			}
		}
		return false
	})()
}
