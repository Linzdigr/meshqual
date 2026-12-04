package ingest

import (
	"os"
	"testing"
)

// The tests build adverts with blank signatures.
func TestMain(m *testing.M) {
	VerifyAdvertSignatures = false
	os.Exit(m.Run())
}
