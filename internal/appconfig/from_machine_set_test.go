package appconfig

import (
	"strings"
	"testing"

	"github.com/google/shlex"
	"github.com/stretchr/testify/require"
	fly "github.com/superfly/fly-go"
	"github.com/superfly/flyctl/internal/machine"
	"github.com/superfly/flyctl/iostreams"
)

func TestQuotePosixWords(t *testing.T) {
	type test struct {
		input    []string
		expected []string
	}
	tests := []test{
		{input: []string{
			"nginx", "-g", "daemon off;",
		}, expected: []string{
			"nginx", "-g", "'daemon off;'",
		}},
		{input: []string{
			"",
		}, expected: []string{
			"",
		}},
		{input: []string{
			"/app",
		}, expected: []string{
			"/app",
		}},
		{input: []string{
			"bundle", "exec", "rake", "db:migrate",
		}, expected: []string{
			"bundle", "exec", "rake", "db:migrate",
		}},
		{input: []string{
			"/release_cmd.sh", "foo", "bar", "baz", "123", "--six=seven",
		}, expected: []string{
			"/release_cmd.sh", "foo", "bar", "baz", "123", "'--six=seven'",
		}},
		{input: []string{
			"echo", "hi there",
		}, expected: []string{
			"echo", `"hi there"`,
		}},
	}
	for _, tc := range tests {
		result := quotePosixWords(tc.input)
		require.EqualValues(t, tc.expected, result)
	}
}

// The saved command is split with shlex again on the next deploy.
func TestQuotePosixWordsRoundTrip(t *testing.T) {
	for _, words := range [][]string{
		{"sh", "-c", "echo 'hello world'"},
		{"echo", "it's"},
		{"sh", "-c", `echo "$HOME" 'a\b'`},
		{"redis-server", "--save", "", "--appendonly", "yes"},
	} {
		got, err := shlex.Split(strings.Join(quotePosixWords(words), " "))
		require.NoError(t, err)
		require.Equal(t, words, got)
	}
}

func TestCacheDiskFromMachine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		disk    *fly.MachineCacheDrive
		want    []CacheDisk
		warning bool
	}{
		{"mounted", &fly.MachineCacheDrive{SizeMB: 1024, Path: "/cache"}, []CacheDisk{{Size: "1024mib", Path: "/cache"}}, false},
		{"raw", &fly.MachineCacheDrive{SizeMB: 1024}, nil, true},
		{"disabled", &fly.MachineCacheDrive{}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ios, _, _, _ := iostreams.Test()
			m := machine.NewLeasableMachine(nil, ios, "test", &fly.Machine{ID: "abc", Config: &fly.MachineConfig{CacheDrive: tc.disk}}, false)
			cfg, warning := fromAppAndOneMachine(t.Context(), "test", m, &processGroupInfo{})
			require.Equal(t, tc.want, cfg.CacheDisks)
			if tc.warning {
				require.Contains(t, warning, "raw cache disk")
				require.Contains(t, warning, "will remove it")
			} else {
				require.Empty(t, warning)
			}
		})
	}
}

func TestProcessGroupsFromMachineSetPortRange(t *testing.T) {
	ios, _, _, _ := iostreams.Test()
	newMachine := func(id string, port fly.MachinePort) *fly.Machine {
		service := fly.MachineService{Protocol: "udp", InternalPort: 5000, Ports: []fly.MachinePort{port}}

		return &fly.Machine{ID: id, Config: &fly.MachineConfig{Services: []fly.MachineService{service}}}
	}
	single := fly.MachinePort{Port: new(80)}
	portRange := fly.MachinePort{StartPort: new(5000), EndPort: new(5010)}
	ms := machine.NewMachineSet(nil, ios, "test", []*fly.Machine{
		newMachine("a", single),
		newMachine("b", single),
		newMachine("c", portRange),
	}, false)

	groups, warning := processGroupsFromMachineSet(t.Context(), ms)

	require.Len(t, groups.services, 1)
	require.Contains(t, warning, "udp:5000-5010 -> 5000")
}
