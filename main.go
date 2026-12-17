// Command refract-silo is the Refract watch-sync plugin for Silo. Silo starts
// it as a plugin process; "refract-silo manifest" prints its manifest.
package main

import (
	_ "embed"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"

	"github.com/refracters/refract-silo/internal/provider"
)

//go:embed manifest.json
var manifestJSON []byte

// version is set at build time (-ldflags "-X main.version=…"); it replaces
// the manifest's version.
var version = ""

func main() {
	server := provider.NewServer(provider.Options{Version: pluginVersion()})
	runtime.ServeManifestWithOptions(
		manifestJSON,
		version,
		runtime.CapabilityServers{WatchSyncProvider: server},
		runtime.WithWatchSyncDeviceAuthorization(server.DeviceAuthorization()),
	)
}

func pluginVersion() string {
	if version != "" {
		return version
	}
	return "0.1.0"
}
