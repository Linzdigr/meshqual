package api

import (
	"os"
	"testing"

	"github.com/yvanferez/meshqual/backend/internal/ingest"
)

// The tests build adverts with blank signatures.
func TestMain(m *testing.M) {
	ingest.VerifyAdvertSignatures = false
	os.Exit(m.Run())
}
