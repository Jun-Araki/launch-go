package support

import (
	"crypto/sha256"

	"github.com/oklog/ulid/v2"
)

// FeatureResourceID lets feature retries reuse their own records.
func FeatureResourceID(siteID, feature string) string {
	sum := sha256.Sum256([]byte(siteID + ":" + feature))
	var id ulid.ULID
	copy(id[:], sum[:])
	return id.String()
}
