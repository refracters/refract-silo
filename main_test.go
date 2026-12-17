package main

import (
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// The host accepts exactly one authentication method per watch-sync
// capability, so the device flow and the personal key are two capabilities
// served by one implementation.
func TestManifestDeclaresOneAuthMethodPerCapability(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("manifest does not load: %v", err)
	}
	want := map[string]pluginv1.WatchSyncAuthMethod{
		"refract":     pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_DEVICE_CODE,
		"refract-key": pluginv1.WatchSyncAuthMethod_WATCH_SYNC_AUTH_METHOD_API_KEY,
	}
	if len(m.GetCapabilities()) != len(want) {
		t.Fatalf("%d capabilities", len(m.GetCapabilities()))
	}
	var first *pluginv1.WatchSyncProviderDescriptor
	for _, capability := range m.GetCapabilities() {
		descriptor := capability.GetWatchSyncProvider()
		methods := descriptor.GetAuthMethods()
		if len(methods) != 1 || methods[0] != want[capability.GetId()] {
			t.Fatalf("capability %q auth methods %v", capability.GetId(), methods)
		}
		if first == nil {
			first = descriptor
			continue
		}
		// Apart from the method, both capabilities offer the same sync.
		if descriptor.GetMaxBatchSize() != first.GetMaxBatchSize() || descriptor.GetSyncDropped() != first.GetSyncDropped() ||
			descriptor.GetScrobblePlayback() != first.GetScrobblePlayback() || len(descriptor.GetConnectionSettings()) != len(first.GetConnectionSettings()) {
			t.Fatalf("capabilities differ: %v / %v", descriptor, first)
		}
	}
	if first.GetProvidesWatchlistOrder() || first.GetProvidesCustomLists() {
		t.Fatal("the manifest claims a feature this plugin does not implement")
	}
	if m.GetPresentation().GetLicenseSpdx() != "Apache-2.0" || m.GetPresentation().GetSourceUrl() != "https://github.com/refracters/refract-silo" {
		t.Fatalf("presentation %v", m.GetPresentation())
	}
}
