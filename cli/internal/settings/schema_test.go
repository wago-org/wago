package settings

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/wago-org/wago/cli/internal/project"
)

func TestProjectSchemaCoversEveryLocalSetting(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Defs map[string]struct {
			Properties map[string]struct {
				PropertyNames struct {
					Enum []string `json:"enum"`
				} `json:"propertyNames"`
			} `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	settingsSchema, ok := schema.Defs["settings"]
	if !ok {
		t.Fatal("schema.json has no local settings definition")
	}
	known := map[string]bool{}
	for section, property := range settingsSchema.Properties {
		for _, name := range property.PropertyNames.Enum {
			known[section+"."+name] = true
		}
	}
	for _, setting := range allKnownBoolean() {
		if !known[setting.Key] {
			t.Errorf("schema.json omits %s", setting.Key)
		}
		delete(known, setting.Key)
	}
	for _, name := range project.RetiredOptimizationNames() {
		key := "optimizations." + name
		if !known[key] {
			t.Errorf("schema.json omits retired v1 setting %s", key)
		}
		delete(known, key)
	}
	for key := range known {
		t.Errorf("schema.json contains unregistered setting %s", key)
	}
}

func TestProjectSchemaIsGeneratedFromRegistrations(t *testing.T) {
	path := filepath.Join("..", "..", "..", "schema.json")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	generated, err := GenerateSchema(source)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, source) {
		t.Fatal("schema.json is stale; run go generate ./cli/internal/settings")
	}
}

func TestManifestValidationCoversEveryLocalSetting(t *testing.T) {
	features := map[string]any{}
	optimizations := map[string]any{}
	cpu := map[string]any{}
	for _, setting := range allKnownBoolean() {
		switch {
		case len(setting.Key) > len("features.") && setting.Key[:len("features.")] == "features.":
			features[setting.Key[len("features."):]] = true
		case len(setting.Key) > len("optimizations.") && setting.Key[:len("optimizations.")] == "optimizations.":
			optimizations[setting.Key[len("optimizations."):]] = true
		case len(setting.Key) > len("cpu.") && setting.Key[:len("cpu.")] == "cpu.":
			cpu[setting.Key[len("cpu."):]] = true
		}
	}
	manifest := map[string]any{
		"$schema": project.SchemaURI,
		"plugins": map[string]any{},
		"settings": map[string]any{
			"features":      features,
			"optimizations": optimizations,
			"cpu":           cpu,
		},
	}
	if err := project.ValidateManifest(manifest); err != nil {
		t.Fatalf("ValidateManifest rejected registered local settings: %v", err)
	}
}
