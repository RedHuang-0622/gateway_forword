package logging

import (
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestFactoryWritesModuleDateShard(t *testing.T) {
	dir := t.TempDir()
	factory := NewFactory(dir)
	factory.now = func() time.Time {
		return time.Date(2026, 7, 6, 1, 2, 3, 0, time.UTC)
	}
	defer func() {
		if err := factory.Close(); err != nil {
			t.Fatal(err)
		}
	}()

	logger, closeFn, err := factory.Logger("proxy")
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	logger.Printf("hello")

	path := filepath.Join(dir, "proxy", "2026-07-06.log")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("expected shard file to contain logs")
	}
}

func TestNilFactoryFallsBackToStdoutLogger(t *testing.T) {
	var factory *Factory
	logger, closeFn, err := factory.Logger("proxy")
	if err != nil {
		t.Fatal(err)
	}
	defer closeFn()
	if logger == nil {
		t.Fatal("expected logger")
	}
	if logger.Flags() != log.LstdFlags {
		t.Fatalf("flags=%d", logger.Flags())
	}
}
