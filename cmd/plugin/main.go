// Command workflow-plugin-digitalocean is a workflow engine external plugin that
// provides DigitalOcean infrastructure provisioning via the typed IaC gRPC
// contract. It runs as a subprocess and communicates with the host (wfctl)
// via the go-plugin protocol.
//
// As of the strict-contracts force-cutover (workflow v0.50.0+, Task 9 of
// docs/plans/2026-05-10-strict-contracts-force-cutover.md), the plugin is
// served via sdk.ServeIaCPlugin which auto-registers every typed
// pb.IaCProvider*Server interface the underlying *DOProvider satisfies.
// The legacy sdk.Serve / PluginService InvokeService string-dispatch
// surface has been removed entirely — there is no fallback path.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"os"

	"github.com/GoCodeAlone/workflow-plugin-digitalocean/internal"
	sdk "github.com/GoCodeAlone/workflow/plugin/external/sdk"
)

// pluginJSON is copied from the repository root by the release workflow before
// GoReleaser builds, and is committed for local builds/tests.
//
//go:embed plugin.json
var pluginJSON []byte

func main() {
	if len(os.Args) > 1 && os.Args[1] == "--wfctl-cli" {
		if len(os.Args) < 4 || os.Args[2] != "digitalocean" {
			fmt.Fprintln(os.Stderr, "digitalocean: expected inspect, app-image, or registry command")
			os.Exit(1)
		}
		var err error
		switch os.Args[3] {
		case "inspect":
			err = internal.RunInspectCLI(context.Background(), os.Args[4:], os.Getenv("DIGITALOCEAN_TOKEN"), os.Stdout)
		case "app-image":
			err = internal.RunGuardedAppCLI(context.Background(), os.Args[4:], os.Getenv("DIGITALOCEAN_TOKEN"), os.Stdout)
		case "registry":
			err = internal.RunGuardedRegistryCLI(context.Background(), os.Args[4:], os.Getenv("DIGITALOCEAN_TOKEN"), os.Stdout)
		default:
			fmt.Fprintln(os.Stderr, "digitalocean: expected inspect, app-image, or registry command")
			os.Exit(1)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	sdk.ServeIaCPlugin(internal.NewIaCServer(), sdk.IaCServeOptions{
		ManifestProvider: sdk.MustEmbedManifest(pluginJSON),
		BuildVersion:     sdk.ResolveBuildVersion(internal.Version),
	})
}
