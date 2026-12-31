package internal

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestInspectManifestRegistersCommand(t *testing.T) {
	var manifests [][]byte
	for _, path := range []string{filepath.Join("..", "plugin.json"), filepath.Join("..", "cmd", "plugin", "plugin.json")} {
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, b)
		var m struct {
			Capabilities struct {
				CLICommands []struct {
					Name string `json:"name"`
				} `json:"cliCommands"`
			} `json:"capabilities"`
		}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(m.Capabilities.CLICommands, func(c struct {
			Name string `json:"name"`
		}) bool {
			return c.Name == "digitalocean"
		}) {
			t.Fatal("DigitalOcean CLI namespace not registered")
		}
	}
	if !bytes.Equal(manifests[0], manifests[1]) {
		t.Fatal("manifest copies drifted")
	}
}
