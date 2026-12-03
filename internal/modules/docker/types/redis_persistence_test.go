package types

import "testing"

func TestRedisAppendOnlySetting(t *testing.T) {
	cases := []struct {
		name        string
		build       map[string]any
		wantEnabled bool
		wantSet     bool
	}{
		{"nil map", nil, false, false},
		{"key absent", map[string]any{"restart_policy": "always"}, false, false},
		{"on", map[string]any{BuildConfigRedisAppendOnly: true}, true, true},
		{"off", map[string]any{BuildConfigRedisAppendOnly: false}, false, true},
		// A value that is not a boolean is treated as never chosen, so a
		// stray string cannot switch persistence handling on.
		{"not a boolean", map[string]any{BuildConfigRedisAppendOnly: "yes"}, false, false},
	}
	for _, c := range cases {
		enabled, set := RedisAppendOnlySetting(c.build)
		if enabled != c.wantEnabled || set != c.wantSet {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", c.name, enabled, set, c.wantEnabled, c.wantSet)
		}
		if RedisAppendOnlyEnabled(c.build) != c.wantEnabled {
			t.Errorf("%s: RedisAppendOnlyEnabled = %v, want %v", c.name, !c.wantEnabled, c.wantEnabled)
		}
	}
}
