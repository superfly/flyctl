package appconfig

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// fuzzConfigSeeds keeps the corpus honest: every fly.toml fixture the package
// already tests with is a seed, so the fuzzer starts from realistic documents
// instead of rediscovering TOML syntax.
func fuzzConfigSeeds(tb testing.TB) [][]byte {
	tb.Helper()

	paths, err := filepath.Glob(filepath.Join("testdata", "*.toml"))
	if err != nil {
		tb.Fatalf("glob testdata: %v", err)
	}

	seeds := make([][]byte, 0, len(paths)+1)
	for _, path := range paths {
		data, err := os.ReadFile(path)
		if err != nil {
			tb.Fatalf("read %s: %v", path, err)
		}
		seeds = append(seeds, data)
	}

	if len(seeds) == 0 {
		tb.Fatal("no fly.toml fixtures found in testdata")
	}

	// The empty document and a bare app name are the two smallest inputs that
	// still reach the fallback path in unmarshalTOML.
	return append(seeds, nil, []byte("app = \"fuzz\""))
}

// FuzzUnmarshalTOML checks that a fly.toml supplied by the user can never panic
// the parser or hand back a half-built config. It then runs the consumers that
// a deploy reaches immediately, because a parse that "succeeds" but yields a
// config those functions cannot handle is the same bug one stack frame later.
func FuzzUnmarshalTOML(f *testing.F) {
	for _, seed := range fuzzConfigSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := unmarshalTOML(data)
		if err != nil {
			if cfg != nil {
				t.Fatalf("unmarshalTOML returned a config together with an error: %v", err)
			}
			return
		}
		if cfg == nil {
			t.Fatal("unmarshalTOML returned (nil, nil)")
		}

		exerciseParsedConfig(t, cfg)
	})
}

// exerciseParsedConfig walks the read-only surface a parsed config must survive.
// Every call here runs on raw user input, so a panic is a robustness bug in the
// config layer rather than a caller mistake.
func exerciseParsedConfig(t *testing.T, cfg *Config) {
	t.Helper()

	_ = cfg.SetMachinesPlatform()
	_ = cfg.ProcessNames()
	_ = cfg.FormatProcessNames()
	_ = cfg.DefaultProcessName()
	_ = cfg.ComputeForGroup(cfg.DefaultProcessName())
	_ = cfg.InternalPort()
	_ = cfg.BuildStrategies()
	_ = cfg.URL()
	_ = cfg.HasUdpService()
	_ = cfg.IsUsingGPU()
	_ = cfg.DeployStrategy()
	_, _ = cfg.DetectComposeFile()
	_ = cfg.DetermineIPType("shared")

	_, _ = cfg.InitCmd(cfg.DefaultProcessName())
	// ToReleaseMachineConfig dereferences [deploy], so only run it when the
	// document actually declares a release command.
	if cfg.Deploy != nil && cfg.Deploy.ReleaseCommand != "" {
		_, _ = cfg.ToReleaseMachineConfig()
	}
	_, _ = cfg.ToConsoleMachineConfig()
	_, _ = cfg.ToDefinition()
	if name := cfg.DefaultProcessName(); name != "" {
		_, _ = cfg.Flatten(name)
	}
}

// fuzzJSONSeeds derives JSON documents from the same fixtures, so the JSON path
// starts from real configs rather than hand-written minimal objects.
func fuzzJSONSeeds(tb testing.TB) [][]byte {
	tb.Helper()

	seeds := [][]byte{[]byte(`{}`), []byte(`{"app":"fuzz"}`)}
	for _, seed := range fuzzConfigSeeds(tb) {
		cfg, err := unmarshalTOML(seed)
		if err != nil || cfg == nil {
			continue
		}
		if encoded, err := json.Marshal(cfg); err == nil {
			seeds = append(seeds, encoded)
		}
	}

	return seeds
}

// fuzzYAMLSeeds does the same for the YAML path.
func fuzzYAMLSeeds(tb testing.TB) [][]byte {
	tb.Helper()

	seeds := [][]byte{[]byte("{}"), []byte("app: fuzz")}
	for _, seed := range fuzzConfigSeeds(tb) {
		cfg, err := unmarshalTOML(seed)
		if err != nil || cfg == nil {
			continue
		}
		if encoded, err := cfg.MarshalAsYAML(); err == nil {
			seeds = append(seeds, encoded)
		}
	}

	return seeds
}

// FuzzUnmarshalJSON covers the JSON form of fly.toml. Fly also accepts configs
// serialized as JSON, so this path handles the same untrusted document as the
// TOML parser and must meet the same bar.
func FuzzUnmarshalJSON(f *testing.F) {
	for _, seed := range fuzzJSONSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := unmarshalJSON(data)
		if err != nil {
			if cfg != nil {
				t.Fatalf("unmarshalJSON returned a config together with an error: %v", err)
			}
			return
		}
		if cfg == nil {
			t.Fatal("unmarshalJSON returned (nil, nil)")
		}

		exerciseParsedConfig(t, cfg)
	})
}

// FuzzUnmarshalYAML covers the YAML form of fly.toml.
func FuzzUnmarshalYAML(f *testing.F) {
	for _, seed := range fuzzYAMLSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := unmarshalYAML(data)
		if err != nil {
			if cfg != nil {
				t.Fatalf("unmarshalYAML returned a config together with an error: %v", err)
			}
			return
		}
		if cfg == nil {
			t.Fatal("unmarshalYAML returned (nil, nil)")
		}

		exerciseParsedConfig(t, cfg)
	})
}

// FuzzConfigRoundTrip asserts the property deploy tooling depends on: a config
// that parses must survive being written back to TOML and read again. A
// serialized config the parser rejects (or that silently loses the app name)
// would break `fly config save` flows on documents the parser just accepted.
func FuzzConfigRoundTrip(f *testing.F) {
	for _, seed := range fuzzConfigSeeds(f) {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg, err := unmarshalTOML(data)
		if err != nil || cfg == nil {
			return
		}

		encoded, err := cfg.marshalTOML()
		if err != nil {
			t.Fatalf("parsed config cannot be serialized again: %v", err)
		}

		roundTripped, err := unmarshalTOML(encoded)
		if err != nil {
			t.Fatalf("serialized config cannot be parsed again: %v\n%s", err, encoded)
		}
		if roundTripped == nil {
			t.Fatalf("serialized config parsed to a nil config:\n%s", encoded)
		}
		if roundTripped.AppName != cfg.AppName {
			t.Fatalf("app name changed across a round trip: %q -> %q", cfg.AppName, roundTripped.AppName)
		}
	})
}
