package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDamagedConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	c, note, err := loadConfig(path)
	if err != nil || note != "" {
		t.Fatalf("first start: %q %v", note, err)
	}
	for _, name := range []string{"before", "last"} {
		c.Tiles[0].Name = name
		if err := saveConfig(path, c); err != nil {
			t.Fatal(err)
		}
	}
	if c, note, err = loadConfig(path); err != nil || note != "" || c.Tiles[0].Name != "last" {
		t.Fatalf("normal start: %q %q %v", c.Tiles[0].Name, note, err)
	}
	st, _ := os.Stat(path)
	zeros := make([]byte, st.Size()) // what a power failure leaves behind
	os.WriteFile(path, zeros, 0o600)
	if c, note, err = loadConfig(path); err != nil || note == "" || c.Tiles[0].Name != "before" {
		t.Fatalf("damaged: %q %q %v", c.Tiles[0].Name, note, err)
	}
	if b, _ := os.ReadFile(path + ".damaged"); len(b) != len(zeros) {
		t.Fatal("the damaged file was not kept")
	}
	if c, note, err = loadConfig(path); err != nil || note != "" || c.Tiles[0].Name != "before" {
		t.Fatalf("start after the repair: %q %q %v", c.Tiles[0].Name, note, err)
	}
	os.WriteFile(path, zeros, 0o600)
	os.WriteFile(path+".bak", []byte("{"), 0o600)
	if c, note, err = loadConfig(path); err != nil || note == "" || c.Tiles[0].Name != defaultConfig().Tiles[0].Name {
		t.Fatalf("both damaged: %q %q %v", c.Tiles[0].Name, note, err)
	}
}
