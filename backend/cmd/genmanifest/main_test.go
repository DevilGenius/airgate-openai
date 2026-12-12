package main

import (
	"bytes"
	"os"
	"testing"
)

func TestGeneratedManifestInSync(t *testing.T) {
	generated, err := renderManifest()
	if err != nil {
		t.Fatal(err)
	}
	path, err := manifestFilePath()
	if err != nil {
		t.Fatal(err)
	}
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, current) {
		t.Fatal("plugin.yaml 与运行时元信息不同步，请执行: go run ./cmd/genmanifest")
	}
	if bytes.Contains(generated, []byte("\n  models:")) || bytes.Contains(generated, []byte("input_price:")) {
		t.Fatal("gateway manifest must not publish a model or price catalog")
	}
}
