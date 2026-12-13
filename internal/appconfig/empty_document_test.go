package appconfig

import (
	"testing"
)

// A config document that parses to nil must behave like an empty config. Before
// the patch pipeline guarded against a nil map, these inputs reached
// patchCompute and panicked with "assignment to entry in nil map".
func TestUnmarshalEmptyDocuments(t *testing.T) {
	t.Run("toml", func(t *testing.T) {
		for _, input := range []string{"", "# only a comment\n", "app = \"fuzz\""} {
			cfg, err := unmarshalTOML([]byte(input))
			if err != nil {
				t.Fatalf("unmarshalTOML(%q) returned an error: %v", input, err)
			}
			if cfg == nil {
				t.Fatalf("unmarshalTOML(%q) returned a nil config", input)
			}
		}
	})

	t.Run("json", func(t *testing.T) {
		for _, input := range []string{"null", "{}"} {
			cfg, err := unmarshalJSON([]byte(input))
			if err != nil {
				t.Fatalf("unmarshalJSON(%q) returned an error: %v", input, err)
			}
			if cfg == nil {
				t.Fatalf("unmarshalJSON(%q) returned a nil config", input)
			}
		}
	})

	t.Run("yaml", func(t *testing.T) {
		for _, input := range []string{"!", "null", "---\n", "{}", ""} {
			cfg, err := unmarshalYAML([]byte(input))
			if err != nil {
				t.Fatalf("unmarshalYAML(%q) returned an error: %v", input, err)
			}
			if cfg == nil {
				t.Fatalf("unmarshalYAML(%q) returned a nil config", input)
			}
		}
	})
}
