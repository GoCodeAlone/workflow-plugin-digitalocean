package internal

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/GoCodeAlone/workflow/plugin/external"
	pb "github.com/GoCodeAlone/workflow/plugin/external/proto"
	"github.com/digitalocean/godo"
)

func TestWorkflowHostConformance_LoadsTypedIaCPlugin(t *testing.T) {
	if os.Getenv("WORKFLOW_IAC_HOST_CONFORMANCE") != "1" {
		t.Skip("set WORKFLOW_IAC_HOST_CONFORMANCE=1 to run host compatibility smoke")
	}

	repoRoot := testRepoRoot(t)
	pluginName := readPluginName(t, filepath.Join(repoRoot, "plugin.json"))

	pluginsDir := filepath.Join(t.TempDir(), "data", "plugins")
	pluginDir := filepath.Join(pluginsDir, pluginName)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	copyFile(t, filepath.Join(repoRoot, "plugin.json"), filepath.Join(pluginDir, "plugin.json"))
	copyFile(t, filepath.Join(repoRoot, "plugin.contracts.json"), filepath.Join(pluginDir, "plugin.contracts.json"))

	build := exec.Command("go", "build", "-o", filepath.Join(pluginDir, pluginName), "./cmd/plugin")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build plugin binary: %v\n%s", err, out)
	}

	mgr := external.NewExternalPluginManager(pluginsDir, nil)
	t.Cleanup(mgr.Shutdown)

	adapter, err := mgr.LoadPlugin(pluginName)
	if err != nil {
		t.Fatalf("load plugin through Workflow external host: %v", err)
	}

	registry := adapter.ContractRegistry()
	if registry == nil {
		t.Fatal("contract registry is nil")
	}
	if !registryHasService(registry, pb.IaCProviderRequired_ServiceDesc.ServiceName) {
		t.Fatalf("contract registry missing required service %q: %v", pb.IaCProviderRequired_ServiceDesc.ServiceName, registry.GetContracts())
	}
	for _, name := range []string{pb.IaCProviderRunner_ServiceDesc.ServiceName, pb.IaCProviderJobCanceler_ServiceDesc.ServiceName, pb.ResourceSensitiveInputDeclarer_ServiceDesc.ServiceName} {
		if !registryHasService(registry, name) {
			t.Fatalf("host did not discover %q", name)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)

	required := pb.NewIaCProviderRequiredClient(adapter.Conn())
	name, err := required.Name(ctx, &pb.NameRequest{})
	if err != nil {
		t.Fatalf("call typed IaCProviderRequired.Name: %v", err)
	}
	if name.GetName() != "digitalocean" {
		t.Fatalf("provider name = %q, want digitalocean", name.GetName())
	}

	capabilities, err := required.Capabilities(ctx, &pb.CapabilitiesRequest{})
	if err != nil {
		t.Fatalf("call typed IaCProviderRequired.Capabilities: %v", err)
	}
	if !capabilitiesHasResource(capabilities, "infra.container_service") {
		t.Fatalf("provider capabilities missing infra.container_service: %v", capabilities.GetCapabilities())
	}
}

func TestWorkflowHostConformance_AppPlatformRunnerLifecycle(t *testing.T) {
	if os.Getenv("WORKFLOW_IAC_HOST_CONFORMANCE") != "1" {
		t.Skip("set WORKFLOW_IAC_HOST_CONFORMANCE=1 to run host compatibility smoke")
	}
	api := newAppJobAPIFake()
	api.app.Spec.Databases = []*godo.AppDatabaseSpec{{Name: "db"}}
	apiServer := appJobHTTPFake(t, api)
	repoRoot := testRepoRoot(t)
	pluginName := readPluginName(t, filepath.Join(repoRoot, "plugin.json"))
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	pluginDir := filepath.Join(pluginsDir, pluginName)
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"plugin.json", "plugin.contracts.json"} {
		copyFile(t, filepath.Join(repoRoot, file), filepath.Join(pluginDir, file))
	}
	// Only the HTTP dependency is redirected. The fixture launches the same
	// NewIaCServer and published SDK used by the production plugin entrypoint.
	build := exec.Command("go", "build", "-o", filepath.Join(pluginDir, pluginName), "./internal/testdata/app-platform-runner")
	build.Dir = repoRoot
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build real-server fixture: %v\n%s", err, output)
	}
	t.Setenv("WORKFLOW_DO_JOB_TEST_API", apiServer.URL)
	t.Setenv("WORKFLOW_DO_JOB_TEST_MANIFEST", filepath.Join(repoRoot, "plugin.json"))
	mgr := external.NewExternalPluginManager(pluginsDir, nil)
	t.Cleanup(mgr.Shutdown)
	adapter, err := mgr.LoadPlugin(pluginName)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{pb.IaCProviderRunner_ServiceDesc.ServiceName, pb.IaCProviderJobCanceler_ServiceDesc.ServiceName} {
		if !registryHasService(adapter.ContractRegistry(), name) {
			t.Fatalf("missing runner contract %s", name)
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	spec := validAppJobSpec()
	client := pb.NewIaCProviderRunnerClient(adapter.Conn())
	handle, err := client.RunJob(ctx, &pb.JobSpec{Name: spec.Name, Target: &pb.ResourceRef{Name: spec.Target.Name, Type: spec.Target.Type, ProviderId: spec.Target.ProviderID}, Image: spec.Image, RunCommand: spec.RunCommand, TimeoutSeconds: 300, EnvVarsSecret: spec.EnvVarsSecret})
	if err != nil {
		t.Fatal(err)
	}
	reply, err := client.JobStatus(ctx, handle)
	if err != nil || reply.GetState() != pb.JobState_JOB_STATE_RUNNING {
		t.Fatalf("native process status: %v %v", reply, err)
	}
	if _, err := pb.NewIaCProviderJobCancelerClient(adapter.Conn()).CancelJob(ctx, reply.GetHandle()); err != nil {
		t.Fatal(err)
	}
	if api.cancels != 1 || len(api.app.Spec.Jobs) != 0 {
		t.Fatal("launched provider did not cancel and clean up")
	}
}

func readPluginName(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read plugin manifest: %v", err)
	}
	var manifest struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse plugin manifest: %v", err)
	}
	if manifest.Name == "" {
		t.Fatal("plugin manifest missing name")
	}
	return manifest.Name
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func registryHasService(registry *pb.ContractRegistry, serviceName string) bool {
	for _, contract := range registry.GetContracts() {
		if contract.GetKind() == pb.ContractKind_CONTRACT_KIND_SERVICE && contract.GetServiceName() == serviceName {
			return true
		}
	}
	return false
}

func capabilitiesHasResource(capabilities *pb.CapabilitiesResponse, resourceType string) bool {
	for _, capability := range capabilities.GetCapabilities() {
		if capability.GetResourceType() == resourceType {
			return true
		}
	}
	return false
}

// TestCapabilityParity_IaCStateBackends asserts that every iac.state backend
// name declared in plugin.json capabilities.iacStateBackends is actually
// served by the plugin — i.e. returned by NewIaCServer().ListBackendNames.
// This guards against a manifest claiming a backend the plugin does not serve.
func TestCapabilityParity_IaCStateBackends(t *testing.T) {
	repoRoot := testRepoRoot(t)
	data, err := os.ReadFile(filepath.Join(repoRoot, "plugin.json"))
	if err != nil {
		t.Fatalf("read plugin.json: %v", err)
	}
	var manifest struct {
		Capabilities struct {
			IaCStateBackends []string `json:"iacStateBackends"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatalf("parse plugin.json: %v", err)
	}

	resp, err := NewIaCServer().ListBackendNames(context.Background(), &pb.ListBackendNamesRequest{})
	if err != nil {
		t.Fatalf("ListBackendNames: %v", err)
	}
	served := make(map[string]bool, len(resp.GetBackendNames()))
	for _, n := range resp.GetBackendNames() {
		served[n] = true
	}

	for _, declared := range manifest.Capabilities.IaCStateBackends {
		if !served[declared] {
			t.Errorf("plugin.json declares iacStateBackends entry %q but ListBackendNames does not serve it (served: %v)",
				declared, resp.GetBackendNames())
		}
	}
}

func TestCapabilityParity_DropletHourlyCap(t *testing.T) {
	repoRoot := testRepoRoot(t)
	for _, path := range []string{"plugin.json", "cmd/plugin/plugin.json"} {
		t.Run(path, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(path)))
			if err != nil {
				t.Fatal(err)
			}
			var manifest struct {
				Capabilities struct {
					IaCProvider struct {
						ConfigSchema map[string]struct {
							Fields map[string]struct {
								Type        string `json:"type"`
								Required    bool   `json:"required"`
								Description string `json:"description"`
							} `json:"fields"`
						} `json:"configSchema"`
					} `json:"iacProvider"`
				} `json:"capabilities"`
			}
			if err := json.Unmarshal(raw, &manifest); err != nil {
				t.Fatal(err)
			}
			fields := manifest.Capabilities.IaCProvider.ConfigSchema["infra.droplet"].Fields
			for _, key := range []string{"max_monthly_usd", "max_hourly_usd"} {
				f, ok := fields[key]
				if !ok || f.Type != "number" || f.Required || f.Description == "" {
					t.Fatalf("missing optional numeric droplet cap descriptor: %s", key)
				}
			}
			for _, key := range []string{"size", "region"} {
				if !strings.Contains(fields[key].Description, "max_hourly_usd") || !strings.Contains(fields[key].Description, "max_monthly_usd") {
					t.Fatalf("missing exact cap prerequisite: %s", key)
				}
			}
			if !strings.Contains(fields["max_hourly_usd"].Description, "not a duration or total-spend limit") {
				t.Fatal("hourly descriptor confuses rate and duration")
			}
		})
	}
}
