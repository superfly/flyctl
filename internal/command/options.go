package command

import (
	"github.com/spf13/cobra"
)

func AnnotateCommand(cmd *cobra.Command, key, value string) {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}

	cmd.Annotations[key] = value
}

func TagV1Command(cmd *cobra.Command) {
	AnnotateCommand(cmd, "apps_v1", "1")
}

func IsAppsV1Command(cmd *cobra.Command) bool {
	_, ok := cmd.Annotations["apps_v1"]

	return ok
}

// TagStreamingCommand marks a command whose output is a live stream rather
// than a result: a terminal session, a remote process's output, a port
// forward, or another program's output passed through. There is nothing for
// --json to describe, so the command tree tests don't ask for one.
func TagStreamingCommand(cmd *cobra.Command) {
	AnnotateCommand(cmd, "streaming", "1")
}

func IsStreamingCommand(cmd *cobra.Command) bool {
	_, ok := cmd.Annotations["streaming"]

	return ok
}
