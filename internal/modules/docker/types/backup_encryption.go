package types

import (
	"errors"
	"strings"
)

// EncryptedBackupSuffix is appended to the object key of a backup that was
// encrypted before upload. It is how a run is recognised as encrypted later:
// the key the run was encrypted with may since have been changed or removed
// from the backup configuration.
const EncryptedBackupSuffix = ".age"

// ErrInvalidBackupEncryptionKey is returned when a backup encryption key is
// not a well-formed age X25519 recipient.
var ErrInvalidBackupEncryptionKey = errors.New("invalid age public key")

const (
	ageRecipientHRP = "age"
	// An X25519 recipient is 32 bytes, which bech32 encodes as 52 data
	// characters plus a 6-character checksum.
	ageRecipientDataLen = 58
	bech32Charset       = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
)

// NormalizeBackupEncryptionKey validates an age X25519 recipient ("age1…")
// and returns it trimmed. An empty value means "no encryption" and is
// returned as "".
//
// The bech32 checksum is verified so that a mistyped key is rejected when the
// backup is configured, not hours later when the scheduled run fails. Only
// the public half is ever accepted: an identity ("AGE-SECRET-KEY-1…") is
// upper-case and has a different prefix, so it fails here.
func NormalizeBackupEncryptionKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", nil
	}
	prefix := ageRecipientHRP + "1"
	if !strings.HasPrefix(key, prefix) || len(key) != len(prefix)+ageRecipientDataLen {
		return "", ErrInvalidBackupEncryptionKey
	}
	values := bech32HRPExpand(ageRecipientHRP)
	for _, c := range key[len(prefix):] {
		v := strings.IndexRune(bech32Charset, c)
		if v < 0 {
			return "", ErrInvalidBackupEncryptionKey
		}
		values = append(values, byte(v))
	}
	if bech32Polymod(values) != 1 {
		return "", ErrInvalidBackupEncryptionKey
	}
	return key, nil
}

// IsEncryptedBackupObject reports whether an object key belongs to a backup
// that was encrypted before upload.
func IsEncryptedBackupObject(objectKey string) bool {
	return strings.HasSuffix(objectKey, EncryptedBackupSuffix)
}

func bech32HRPExpand(hrp string) []byte {
	out := make([]byte, 0, len(hrp)*2+1+ageRecipientDataLen)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]>>5)
	}
	out = append(out, 0)
	for i := 0; i < len(hrp); i++ {
		out = append(out, hrp[i]&31)
	}
	return out
}

func bech32Polymod(values []byte) uint32 {
	generators := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i, g := range generators {
			if (top>>uint(i))&1 == 1 {
				chk ^= g
			}
		}
	}
	return chk
}
