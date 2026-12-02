package cmd

import (
	"fmt"
	"runtime/debug"
	"strings"

	"github.com/spf13/cobra"
)

// Version is injected at build time via -ldflags "-X github.com/WariKoda/drift/cmd.Version=x.y.z"
var Version = "dev"

var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print drift version",
	Run: func(cmd *cobra.Command, args []string) {
		fmt.Fprintf(cmd.OutOrStdout(), "drift %s\n", resolvedVersion())
	},
}

func init() {
	rootCmd.AddCommand(versionCmd)
	// A root command with a version makes Cobra add --version and -v. The
	// template gives them the line the version command prints.
	rootCmd.Version = resolvedVersion()
	rootCmd.SetVersionTemplate("drift {{.Version}}\n")
}

func resolvedVersion() string {
	if Version != "" && Version != "dev" {
		return Version
	}

	info, ok := debug.ReadBuildInfo()
	if !ok {
		return Version
	}

	if info.Main.Version != "" && info.Main.Version != "(devel)" {
		return info.Main.Version
	}

	var revision string
	var dirty bool
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			revision = setting.Value
		case "vcs.modified":
			dirty = strings.EqualFold(setting.Value, "true")
		}
	}

	if len(revision) > 7 {
		revision = revision[:7]
	}
	switch {
	case revision != "" && dirty:
		return "dev-" + revision + "-dirty"
	case revision != "":
		return "dev-" + revision
	case dirty:
		return "dev-dirty"
	}

	return Version
}
