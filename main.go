package main

import (
	_ "embed"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/sweatyeggs69/Sync-State/internal/syncstate"
)

// version is set at build time with -ldflags "-X main.version=...".
var version string

//go:embed manifest.json
var manifestJSON []byte

func main() {
	runner := &syncstate.Runner{Store: syncstate.HostStore{}, Jitter: 20 * time.Second}
	runtime.ServeManifestWithOptions(manifestJSON, version,
		runtime.CapabilityServers{ScheduledTask: runner},
		runtime.WithConfigure(runner.Configure),
		runtime.WithConfigurationChecks(runner),
	)
}
