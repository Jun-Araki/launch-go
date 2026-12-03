package types

import (
	"errors"
	"testing"
)

// Public halves of throwaway keys. The first was generated with age-keygen
// 1.2.1 for this test; the second is the example from the age README.
const (
	testAgeRecipient   = "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj2"
	readmeAgeRecipient = "age1ql3z7hjy54pw3hyww5ayyfg7zqgvc7w3j2elw8zmrj2kg5sfn9aqmcac8p"
)

func TestNormalizeBackupEncryptionKey_Accepts(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{testAgeRecipient, testAgeRecipient},
		{"  " + testAgeRecipient + "\n", testAgeRecipient},
		{readmeAgeRecipient, readmeAgeRecipient},
	} {
		got, err := NormalizeBackupEncryptionKey(tc.in)
		if err != nil {
			t.Errorf("%q: unexpected error %v", tc.in, err)
		}
		if got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestNormalizeBackupEncryptionKey_Rejects(t *testing.T) {
	// One character changed: right shape, wrong checksum.
	typo := "age13qat0skylk0wc7pt3njqxhratxaundvul7wfkuhy82crhlj7s30q5wfqj3"
	for name, in := range map[string]string{
		"typo fails the checksum":   typo,
		"too short":                 testAgeRecipient[:len(testAgeRecipient)-1],
		"too long":                  testAgeRecipient + "q",
		"upper case":                "AGE13QAT0SKYLK0WC7PT3NJQXHRATXAUNDVUL7WFKUHY82CRHLJ7S30Q5WFQJ2",
		"secret key":                "AGE-SECRET-KEY-1QQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQQ",
		"character outside bech32":  "age1" + "b" + testAgeRecipient[5:],
		"shell metacharacters":      "age1$(touch /tmp/x)aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"ssh key":                   "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIExample",
		"two recipients in a field": testAgeRecipient + " " + testAgeRecipient,
	} {
		if _, err := NormalizeBackupEncryptionKey(in); !errors.Is(err, ErrInvalidBackupEncryptionKey) {
			t.Errorf("%s: got %v, want ErrInvalidBackupEncryptionKey", name, err)
		}
	}
}

func TestIsEncryptedBackupObject(t *testing.T) {
	if !IsEncryptedBackupObject("prod/app/2026-12-03/run.sql.gz.age") {
		t.Error("an .age object must be reported as encrypted")
	}
	if IsEncryptedBackupObject("prod/app/2026-12-03/run.sql.gz") {
		t.Error("a plain .gz object must not be reported as encrypted")
	}
}
