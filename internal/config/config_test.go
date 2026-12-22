package config

import (
	"os"
	"testing"
)

func TestAModelsFieldsComeOnlyFromTheFile(t *testing.T) {
	t.Setenv("MF_HOME", t.TempDir())
	// One model, at a place where the defaults have one that can see: the
	// file leaves "vision" out because it is false.
	os.WriteFile(Path(), []byte(`{"models": [{"name": "a", "model": "a"}, {"name": "b", "model": "b"},
		{"name": "c", "model": "c"}, {"name": "d", "model": "d"}, {"name": "e", "model": "e"}]}`), 0644)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Models) != 5 {
		t.Fatalf("the file's models replace the defaults: %d", len(c.Models))
	}
	for _, m := range c.Models {
		if m.Vision || m.VisionOnly || m.Strength != 0 || m.Ctx != 0 {
			t.Errorf("%s took a default model's settings: %+v", m.Name, m)
		}
	}
	os.WriteFile(Path(), []byte(`{}`), 0644)
	if c, _ := Load(); len(c.Models) != len(Default().Models) {
		t.Error("no models in the file: the defaults")
	}
}
