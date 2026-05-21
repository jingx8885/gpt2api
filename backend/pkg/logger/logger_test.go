package logger

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/kleinai/backend/pkg/config"
)

func TestHealthLoggerWritesSeparateFile(t *testing.T) {
	resetForTest()
	t.Cleanup(resetForTest)

	dir := t.TempDir()
	cfg := &config.Config{
		App: config.App{Name: "kleinai", Env: "test"},
		Logger: config.Logger{
			Level:      "info",
			Dir:        dir,
			MaxSizeMB:  10,
			MaxAgeDays: 1,
			Compress:   false,
			Console:    false,
		},
	}
	if err := Init(cfg); err != nil {
		t.Fatalf("Init() error = %v", err)
	}

	L().Info("app-line")
	Health().Info("health-line")
	Sync()

	appRaw, err := os.ReadFile(filepath.Join(dir, "app.log"))
	if err != nil {
		t.Fatalf("read app.log: %v", err)
	}
	healthRaw, err := os.ReadFile(filepath.Join(dir, "health.log"))
	if err != nil {
		t.Fatalf("read health.log: %v", err)
	}
	app := string(appRaw)
	health := string(healthRaw)
	if !strings.Contains(app, "app-line") {
		t.Fatalf("app.log missing app line: %s", app)
	}
	if strings.Contains(app, "health-line") {
		t.Fatalf("app.log contains health line: %s", app)
	}
	if !strings.Contains(health, "health-line") {
		t.Fatalf("health.log missing health line: %s", health)
	}
}

func resetForTest() {
	base = nil
	healthLog = nil
	once = sync.Once{}
	initErr = nil
}
