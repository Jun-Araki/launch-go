package types

// BuildConfigRedisAppendOnly is the build_config key that records whether a
// managed Redis runs with AOF (append-only file) persistence.
//
// The key has three states, and the difference matters:
//
//   - absent: nobody has touched the setting. The run script contains no
//     persistence handling at all, exactly as before the setting existed.
//   - false:  AOF was switched off. The run script takes a snapshot of a
//     running AOF instance before recreating it without the flag.
//   - true:   AOF is on. The container starts with `--appendonly yes`.
const BuildConfigRedisAppendOnly = "redis_appendonly"

// RedisAppendOnlySetting reads the AOF setting out of a database's
// build_config. set is false when the key is absent or is not a boolean.
func RedisAppendOnlySetting(buildConfig map[string]any) (enabled, set bool) {
	raw, ok := buildConfig[BuildConfigRedisAppendOnly]
	if !ok {
		return false, false
	}
	enabled, ok = raw.(bool)
	if !ok {
		return false, false
	}
	return enabled, true
}

// RedisAppendOnlyEnabled reports whether AOF is switched on.
func RedisAppendOnlyEnabled(buildConfig map[string]any) bool {
	enabled, _ := RedisAppendOnlySetting(buildConfig)
	return enabled
}
