package main

import (
	"log"

	"github.com/DevilGenius/airgate-openai/backend/internal/gateway"
	"github.com/DevilGenius/airgate-sdk/devkit/manifest"
)

func renderManifest() ([]byte, error) {
	return manifest.Gateway(&gateway.OpenAIGateway{}, gateway.PluginMode, gateway.PluginMinCoreVersion, gateway.PluginDependencies())
}

func manifestFilePath() (string, error) { return manifest.GatewayPath() }

func main() {
	if err := manifest.Write(manifestFilePath, renderManifest); err != nil {
		log.Fatal(err)
	}
}
