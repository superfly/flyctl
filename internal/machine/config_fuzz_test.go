package machine

import (
	"encoding/json"
	"testing"

	fly "github.com/superfly/fly-go"
)

// FuzzMachineConfigJSON covers the Machines API payload rather than the file on
// disk: flyctl unmarshals these configs straight from API responses and user
// JSON, then deep-copies them before every mutation. The custom
// MachineConfig.UnmarshalJSON (cache_disk/cache_drive aliasing) is exactly the
// kind of hand-written decoder that benefits from adversarial input.
func FuzzMachineConfigJSON(f *testing.F) {
	for _, seed := range []string{
		`null`,
		`{}`,
		`[]`,
		`{"image":"registry.fly.io/app:deployment-01","guest":{"cpu_kind":"shared","cpus":1,"memory_mb":256}}`,
		`{"cache_disk":"vol_abc"}`,
		`{"cache_drive":"vol_abc"}`,
		`{"cache_disk":"vol_a","cache_drive":"vol_a"}`,
		`{"cache_disk":"vol_a","cache_drive":"vol_b"}`,
		`{"init":{"exec":["/bin/sh"]},"restart":{"policy":"always"},"env":{"A":"B"},"metadata":{"fly_process_group":"app"}}`,
		`{"mounts":[{"volume":"vol_1","path":"/data"}],"services":[{"ports":[{"port":443}],"protocol":"tcp","internal_port":8080}]}`,
		`{"checks":{"web":{"type":"http","port":8080,"interval":"10s"}}}`,
		`{"statics":[{"guest_path":"/app/public","url_prefix":"/static"}]}`,
		`{"guest":{"gpu_kind":"a10","cpus":1},"spot":{"price":1}}`,
	} {
		f.Add([]byte(seed))
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var config fly.MachineConfig
		if err := json.Unmarshal(data, &config); err != nil {
			return
		}

		// CloneConfig starts every config mutation in flyctl, and helpers.Clone
		// panics when the deep copy fails, so a copy failure here is a crash.
		cloned := CloneConfig(&config)
		if cloned == nil {
			t.Fatal("CloneConfig returned nil for a non-nil config")
		}

		encoded, err := json.Marshal(cloned)
		if err != nil {
			t.Fatalf("cloned config cannot be marshalled: %v", err)
		}

		// Whatever flyctl sends back to the Machines API has to be readable by
		// the same decoder that produced it.
		var reparsed fly.MachineConfig
		if err := json.Unmarshal(encoded, &reparsed); err != nil {
			t.Fatalf("serialized config cannot be parsed again: %v\n%s", err, encoded)
		}
	})
}
