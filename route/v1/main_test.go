package v1

import (
	"os"
	"testing"
	"time"

	"github.com/ReCasaOS/CasaOS-Common/utils/logger"
)

func TestMain(m *testing.M) {
	// The handlers log through CasaOS-Common's logger, nil until initialised:
	// an alerts test whose channel fails logs its failure.
	logger.LogInitConsoleOnly()
	// set before any shell starts: the pingers of earlier tests outlive them and read it
	wsPingEvery = 20 * time.Millisecond
	os.Exit(m.Run())
}
