package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/projectfile"
)

func TestMachineJSONLargeSource(t *testing.T) {
	t.Chdir(t.TempDir())
	data := strings.Repeat(" ", 1<<20) + `{"image":"nginx"}`
	require.NoError(t, os.WriteFile("machine.json", []byte(data), 0o600))
	t.Run("project", func(t *testing.T) {
		var m fly.MachineConfig
		require.NoError(t, ParseProjectConfig(&m, projectfile.At("."), "machine.json"))
		require.Equal(t, "nginx", m.Image)
	})
	t.Run("explicit", func(t *testing.T) {
		var m fly.MachineConfig
		require.NoError(t, ParseConfig(&m, "machine.json"))
		require.Equal(t, "nginx", m.Image)
	})

	// A JSON extension does not raise the limit for a file being uploaded.
	var m fly.MachineConfig
	err := ParseConfig(&m, `{"files":[{"guest_path":"/config","local_path":"machine.json"}]}`)
	require.ErrorContains(t, err, "exceeds 1 MiB")
}

func TestMachineJSONInvalidEntries(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, input := range []string{
		`{"files":[null]}`, `{"containers":[null]}`, `{"containers":[{"name":"web","files":[null]}]}`,
	} {
		var m fly.MachineConfig
		require.ErrorContains(t, ParseConfig(&m, input), "null", input)
	}
	require.NoError(t, os.WriteFile("bad.json", []byte(`{"files":`), 0o600))
	require.ErrorContains(t, ParseConfig(&fly.MachineConfig{}, "bad.json"), "bad.json")
}

func TestMachineJSONFileSources(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	path := filepath.Join(dir, "machine.json")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "data"), []byte("abc"), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`{"files":[
		{"guest_path":"/local","local_path":"data","raw_value":null},
		{"guest_path":"/literal","raw_value":"YWJj"},
		{"guest_path":"/secret","secret_name":"EXAMPLE"}
	]}`), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, path))
	require.Len(t, m.Files, 3)
	require.Equal(t, new("YWJj"), m.Files[0].RawValue)
	require.Equal(t, "YWJj", *m.Files[1].RawValue)
	require.Equal(t, "EXAMPLE", *m.Files[2].SecretName)
	require.NoError(t, ParseProjectConfig(&m, projectfile.At(dir), path))
	require.Error(t, ParseProjectConfig(&m, projectfile.At(t.TempDir()), path))
}

func TestMachineJSONFileUpdates(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "replacement"), []byte("new"), 0o600))
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, `{
		"files":[{"guest_path":"/plain","raw_value":"b2xk","mode":384},{"guest_path":"/secret","secret_name":"EXAMPLE"}],
		"containers":[{"name":"web","files":[{"guest_path":"/plain","secret_name":"WEB","mode":420}]}]
	}`))
	require.NoError(t, ParseConfig(&m, `{
		"files":[{"guest_path":"/secret"},{"guest_path":"/plain","mode":420}],
		"containers":[{"name":"web","files":[{"guest_path":"/plain"}]}]
	}`))
	require.Equal(t, &fly.File{GuestPath: "/secret", SecretName: new("EXAMPLE")}, m.Files[0])
	require.Equal(t, &fly.File{GuestPath: "/plain", RawValue: new("b2xk"), Mode: 420}, m.Files[1])
	require.Equal(t, &fly.File{GuestPath: "/plain", SecretName: new("WEB"), Mode: 420}, m.Containers[0].Files[0])

	require.NoError(t, ParseConfig(&m, `{
		"files":[{"guest_path":"/secret","local_path":"replacement"},{"guest_path":"/plain","secret_name":"NEW"}],
		"containers":[{"name":"web","files":[{"guest_path":"/plain","local_path":"replacement","raw_value":null}]}]
	}`))
	require.Equal(t, &fly.File{GuestPath: "/secret", RawValue: new("bmV3")}, m.Files[0])
	require.Equal(t, &fly.File{GuestPath: "/plain", SecretName: new("NEW"), Mode: 420}, m.Files[1])
	require.Equal(t, &fly.File{GuestPath: "/plain", RawValue: new("bmV3"), Mode: 420}, m.Containers[0].Files[0])
}

func TestMachineJSONRenameWithReplacement(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("settings", []byte("new"), 0o600))
	for _, tc := range []struct{ source, want string }{
		{`"raw_value":"YmFy"`, "YmFy"},
		{`"local_path":"settings"`, "bmV3"},
	} {
		m := fly.MachineConfig{Files: []*fly.File{{GuestPath: "/old", SecretName: new("OLD"), Mode: 0o600}}}
		require.NoError(t, ParseConfig(&m, `{"files":[{"guest_path":"/new",`+tc.source+`}]}`))
		require.Equal(t, []*fly.File{{GuestPath: "/new", RawValue: &tc.want, Mode: 0o600}}, m.Files)
	}
}

func TestMachineJSONRenameWithOverride(t *testing.T) {
	m := fly.MachineConfig{Files: []*fly.File{{GuestPath: "/old", RawValue: new("b2xk"), Mode: 0o600}}}
	const patch = `{"files":[{"guest_path":"/new","local_path":"missing"}]}`
	require.NoError(t, ParseConfig(&m, patch, &fly.File{GuestPath: "/new", RawValue: new("bmV3")}))
	require.Nil(t, m.Files[0].RawValue)
	require.Equal(t, "/new", m.Files[0].GuestPath)
}

func TestMachineJSONRenameDoesNotInheritOnDeploy(t *testing.T) {
	m := fly.MachineConfig{Containers: []*fly.ContainerConfig{{
		Name: "web", Image: "nginx", ExtraEnv: map[string]string{"PORT": "80"},
		Files: []*fly.File{{GuestPath: "/old", RawValue: new("b2xk")}},
	}}}
	require.NoError(t, ParseProjectConfig(&m, projectfile.At("."), `{"containers":[{"name":"worker","image":"worker:v1"}]}`))
	require.Equal(t, []*fly.ContainerConfig{{Name: "worker", Image: "worker:v1"}}, m.Containers)
}

func TestMachineJSONModeOnlyUpdate(t *testing.T) {
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, `{
		"files":[{"guest_path":"/plain","raw_value":"b2xk"},{"guest_path":"/secret","secret_name":"EXAMPLE"}],
		"containers":[{"name":"web","files":[{"guest_path":"/config","image_config":"."}]}]
	}`))
	require.NoError(t, ParseConfig(&m, `{
		"files":[{"mode":420},{"mode":384}],
		"containers":[{"name":"web","files":[{"mode":384}]}]
	}`))
	require.Equal(t, &fly.File{GuestPath: "/plain", RawValue: new("b2xk"), Mode: 420}, m.Files[0])
	require.Equal(t, &fly.File{GuestPath: "/secret", SecretName: new("EXAMPLE"), Mode: 384}, m.Files[1])
	require.Equal(t, &fly.File{GuestPath: "/config", ImageConfig: new("."), Mode: 384}, m.Containers[0].Files[0])
}

func TestMachineJSONRenameWithSiblings(t *testing.T) {
	const initial = `{
		"files":[{"guest_path":"/a","raw_value":"YQ==","mode":384},{"guest_path":"/b","secret_name":"B"}],
		"containers":[
			{"name":"web","image":"nginx","env":{"PORT":"80"},"files":[{"guest_path":"/a","secret_name":"A","mode":416},{"guest_path":"/b","secret_name":"B"}]},
			{"name":"worker","image":"job"}
		]
	}`
	for _, tc := range []struct {
		name, patch, image string
		index              int
	}{
		{"in place", `[{"name":"proxy"},{"name":"worker"}]`, "nginx", 0},
		{"new image", `[{"name":"proxy","image":"next"},{"name":"worker"}]`, "next", 0},
		{"reordered", `[{"name":"worker"},{"name":"proxy"}]`, "nginx", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m fly.MachineConfig
			require.NoError(t, ParseConfig(&m, initial))
			require.NoError(t, ParseConfig(&m, `{"containers":`+tc.patch+`}`))
			proxy := m.Containers[tc.index]
			require.Equal(t, tc.image, proxy.Image)
			require.Equal(t, "80", proxy.ExtraEnv["PORT"])
			require.Len(t, proxy.Files, 2)
			require.Equal(t, "job", m.Containers[1-tc.index].Image)
			require.Empty(t, m.Containers[1-tc.index].Files)
		})
	}
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, initial))
	require.NoError(t, ParseConfig(&m, `{
		"files":[{"guest_path":"/new"},{"guest_path":"/b"}],
		"containers":[{"name":"web","files":[{"guest_path":"/b"},{"guest_path":"/new"}]},{"name":"worker"}]
	}`))
	require.Equal(t, &fly.File{GuestPath: "/new", RawValue: new("YQ=="), Mode: 0o600}, m.Files[0])
	require.Equal(t, &fly.File{GuestPath: "/new", SecretName: new("A"), Mode: 0o640}, m.Containers[0].Files[1])
	require.Equal(t, new("B"), m.Containers[0].Files[0].SecretName)
}

func TestMachineJSONDoesNotReuseMatchedOrRemovedFiles(t *testing.T) {
	for _, patch := range []string{
		`[{"name":"web"},{"name":"web"}]`,
		`[{"name":"web"},{"name":"worker","files":[]},{"name":"new","image":"img"}]`,
		`[{"name":"new","image":"img"}]`,
	} {
		var m fly.MachineConfig
		require.NoError(t, ParseConfig(&m, `{"containers":[{"name":"web"},{"name":"worker","files":[{"guest_path":"/config","secret_name":"WORKER"}]}]}`))
		require.NoError(t, ParseConfig(&m, `{"containers":`+patch+`}`))
		for _, container := range m.Containers {
			require.Empty(t, container.Files)
		}
	}
}

func TestMachineJSONFilesStayWithContainer(t *testing.T) {
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, `{"containers":[
		{"name":"web","image":"web:v1","files":[{"guest_path":"/config","secret_name":"WEB"}]},
		{"name":"worker","image":"worker:v1","files":[{"guest_path":"/config","secret_name":"WORKER"}]}
	]}`))
	require.NoError(t, ParseConfig(&m, `{"containers":[
		{"name":"worker","files":[{"guest_path":"/config"}]},
		{"name":"web"}
	]}`))
	require.Equal(t, "worker:v1", m.Containers[0].Image)
	require.Equal(t, "WORKER", *m.Containers[0].Files[0].SecretName)
	require.Equal(t, "WEB", *m.Containers[1].Files[0].SecretName)

	// A single unmatched pair is a rename, even when another entry clears its files.
	require.NoError(t, ParseConfig(&m, `{"containers":[{"name":"worker","files":[]},{"name":"other"}]}`))
	require.Empty(t, m.Containers[0].Files)
	require.Equal(t, "WEB", *m.Containers[1].Files[0].SecretName)

	// Inserting a new sibling must not copy the files previously at its index.
	require.NoError(t, ParseConfig(&m, `{"containers":[{"name":"worker","files":[]},{"name":"new","image":"new"},{"name":"other"}]}`))
	require.Empty(t, m.Containers[0].Files)
	require.Empty(t, m.Containers[1].Files)
	require.Equal(t, "WEB", *m.Containers[2].Files[0].SecretName)
	require.NoError(t, ParseConfig(&m, `{"containers":[{"name":"other"}]}`))
	require.Equal(t, "WEB", *m.Containers[0].Files[0].SecretName)
}

func TestMachineJSONRenamesWithNewImages(t *testing.T) {
	var m fly.MachineConfig
	require.NoError(t, ParseConfig(&m, `{"containers":[
		{"name":"web","files":[{"guest_path":"/config","raw_value":"YQ=="}]},
		{"name":"worker","files":[{"guest_path":"/config","secret_name":"WORKER"}]}
	]}`))
	// Updates keep omitted settings by position when all names change.
	// An explicit empty list still clears the files on that container.
	require.NoError(t, ParseConfig(&m, `{"containers":[
		{"name":"one","image":"img","files":[]},{"name":"two","image":"img"}
	]}`))
	require.Empty(t, m.Containers[0].Files)
	require.Equal(t, []*fly.File{{GuestPath: "/config", SecretName: new("WORKER")}}, m.Containers[1].Files)
}

func TestMachineJSONMixedRenames(t *testing.T) {
	const initial = `{
		"files":[{"guest_path":"/a","raw_value":"YQ==","mode":384},{"guest_path":"/b","secret_name":"B"}],
		"containers":[
			{"name":"web","image":"nginx","env":{"PORT":"80"},"files":[{"guest_path":"/a","raw_value":"YQ==","mode":384},{"guest_path":"/b","secret_name":"B"}]},
			{"name":"worker","image":"job"}
		]
	}`
	for _, tc := range []struct{ name, patch string }{
		{"append", `{
			"files":[{"guest_path":"/new"},{"guest_path":"/b"},{"guest_path":"/c","raw_value":"Yw=="}],
			"containers":[{"name":"front"},{"name":"worker"},{"name":"db","image":"postgres"}]
		}`},
		{"remove", `{"files":[{"guest_path":"/new"}],"containers":[{"name":"front"}]}`},
		{"both", `{
			"files":[{"guest_path":"/new"},{"guest_path":"/other"}],
			"containers":[{"name":"front","files":[{"guest_path":"/new"},{"guest_path":"/other"}]},{"name":"jobs"}]
		}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m fly.MachineConfig
			require.NoError(t, ParseConfig(&m, initial))
			require.NoError(t, ParseConfig(&m, tc.patch))
			require.Equal(t, &fly.File{GuestPath: "/new", RawValue: new("YQ=="), Mode: 0o600}, m.Files[0])
			require.Equal(t, "nginx", m.Containers[0].Image)
			require.Equal(t, "80", m.Containers[0].ExtraEnv["PORT"])
			if tc.name == "both" {
				require.Equal(t, "job", m.Containers[1].Image)
				require.Equal(t, new("B"), m.Files[1].SecretName)
				require.Equal(t, m.Files, m.Containers[0].Files)
			}
			if tc.name == "append" {
				require.Equal(t, &fly.ContainerConfig{Name: "db", Image: "postgres"}, m.Containers[2])
			}
		})
	}
}
