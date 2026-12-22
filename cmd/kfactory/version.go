package main

import (
	"fmt"
	"io"
	goruntime "runtime"
	"runtime/debug"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/buildinfo"
	"github.com/spf13/cobra"
)

type versionInfo struct {
	Version    string `json:"version"`
	Commit     string `json:"commit,omitempty"`
	CommitTime string `json:"commit_time,omitempty"`
	Modified   bool   `json:"modified,omitempty"`
	Go         string `json:"go_version"`
	Platform   string `json:"platform"`
}

func readVersion() versionInfo {
	v := versionInfo{Version: buildinfo.Version, Go: goruntime.Version(), Platform: goruntime.GOOS + "/" + goruntime.GOARCH}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, s := range info.Settings {
			switch s.Key {
			case "vcs.revision":
				v.Commit = s.Value
			case "vcs.time":
				v.CommitTime = s.Value
			case "vcs.modified":
				v.Modified = s.Value == "true"
			}
		}
	}
	return v
}

func newVersion() *cobra.Command {
	var format string
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print the version and how this binary was built",
		Long: `Print the version and how this binary was built. "kfactory --version" prints
the version alone.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := readVersion()
			return emit(cmd, format, v, func(w io.Writer) error {
				fmt.Fprintf(w, "kfactory %s\n", v.Version)
				if v.Commit != "" {
					state := ""
					if v.Modified {
						state = ", modified"
					}
					fmt.Fprintf(w, "commit %s (%s%s)\n", v.Commit, v.CommitTime, state)
				}
				_, err := fmt.Fprintf(w, "%s %s\n", v.Go, v.Platform)
				return err
			})
		},
	}
	formatFlag(cmd, &format)
	return cmd
}
