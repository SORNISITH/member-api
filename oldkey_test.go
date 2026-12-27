package memberapi

import (
	"bytes"
	"testing"
)

func TestOldKeyOpensDocuments(t *testing.T) {
	eachDatabase(t, func(t *testing.T, config Config) {
		config.Store = &memory{files: map[string][]byte{}}
		open := func(key string, old ...string) *Module {
			config.Key, config.OldKeys = bytes.Repeat([]byte(key), 32), nil
			for _, k := range old {
				config.OldKeys = append(config.OldKeys, bytes.Repeat([]byte(k), 32))
			}
			m := New(config)
			if err := m.Init(); err != nil {
				t.Fatal(err)
			}
			return m
		}
		picture := []byte("\x89PNG\r\n\x1a\n0000")
		if _, err := open("a").Ask(t.Context(), "ann", "passport", "Ann", [][]byte{picture}); err != nil {
			t.Fatal(err)
		}
		if got, err := open("b", "x", "a").Document(t.Context(), "ann", 0); err != nil || !bytes.Equal(got, picture) {
			t.Error("the old key does not open it: ", err)
		}
		if _, err := open("b").Document(t.Context(), "ann", 0); err == nil {
			t.Error("opened without the right key")
		}
	})
}
