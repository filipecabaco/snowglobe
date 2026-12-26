package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/filipecabaco/snowglobe/internal/docker"
	"github.com/filipecabaco/snowglobe/internal/rootfs"
)

func image(labels map[string]string, cmd ...string) *docker.Image {
	img := &docker.Image{Architecture: "386"}
	img.Config.Cmd = cmd
	img.Config.Labels = labels
	return img
}

func TestResolveDefaults(t *testing.T) {
	s, err := Resolve(Options{Source: "alpine"}, image(nil, "/bin/sh"))
	if err != nil {
		t.Fatal(err)
	}
	if s.Command != "'/bin/sh'" || s.Ready != "" || s.Memory != 512 || s.Title != "alpine" || s.Warm != nil {
		t.Errorf("%+v", s)
	}
}

func TestResolveLabelsThenFlags(t *testing.T) {
	labels := map[string]string{
		"snowglobe.title": "From label", "snowglobe.ready": "iex(1)> ", "snowglobe.memory": "256",
	}

	s, _ := Resolve(Options{}, image(labels, "iex"))
	if s.Title != "From label" || s.Ready != "iex(1)> " || s.Memory != 256 {
		t.Errorf("labels not applied: %+v", s)
	}

	s, _ = Resolve(Options{Title: "From flag", Memory: 128}, image(labels, "iex"))
	if s.Title != "From flag" || s.Memory != 128 {
		t.Errorf("flags should win: %+v", s)
	}
}

func TestResolveCmdDropsImageReady(t *testing.T) {
	labels := map[string]string{"snowglobe.ready": "iex(1)> "}

	s, _ := Resolve(Options{Cmd: "erl"}, image(labels, "iex"))
	if s.Command != "erl" || s.Ready != "" {
		t.Errorf("the image's ready marker belongs to its own command: %+v", s)
	}

	s, _ = Resolve(Options{Cmd: "erl", Ready: "1> "}, image(labels, "iex"))
	if s.Ready != "1> " {
		t.Errorf("an explicit --ready still applies: %+v", s)
	}
}

func TestResolveErrors(t *testing.T) {
	if _, err := Resolve(Options{}, image(nil)); err == nil {
		t.Error("an image with no command should need --cmd")
	}
	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.memory": "lots"}, "sh")); err == nil {
		t.Error("a non-numeric memory label should fail")
	}
	if _, err := Resolve(Options{Warm: "("}, image(nil, "sh")); err == nil {
		t.Error("a bad warm pattern should fail")
	}
}

func TestResolveExercise(t *testing.T) {
	labels := map[string]string{"snowglobe.exercise": `["h Enum.map", "1 + 1"]`}

	s, _ := Resolve(Options{}, image(labels, "iex"))
	if len(s.Exercise) != 2 || s.Exercise[0] != "h Enum.map" {
		t.Errorf("label exercises: %+v", s.Exercise)
	}

	s, _ = Resolve(Options{Cmd: "erl"}, image(labels, "iex"))
	if len(s.Exercise) != 0 {
		t.Errorf("exercises belong to the image's own command: %+v", s.Exercise)
	}

	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.exercise": "h Enum"}, "iex")); err == nil {
		t.Error("a non-JSON exercise label should fail")
	}
}

func TestResolveNetwork(t *testing.T) {
	s, _ := Resolve(Options{}, image(nil, "sh"))
	if s.Network != "none" {
		t.Errorf("networking should be off by default: %q", s.Network)
	}
	s, _ = Resolve(Options{}, image(map[string]string{"snowglobe.network": "fetch"}, "sh"))
	if s.Network != "fetch" {
		t.Errorf("label: %q", s.Network)
	}
	if _, err := Resolve(Options{Network: "carrier-pigeon"}, image(nil, "sh")); err == nil {
		t.Error("an unknown backend should fail")
	}
}

func TestResolveGPU(t *testing.T) {
	s, _ := Resolve(Options{Network: "fetch"}, image(nil, "sh"))
	if s.GPU {
		t.Error("the GPU should be off by default")
	}
	s, err := Resolve(Options{}, image(map[string]string{"snowglobe.network": "fetch", "snowglobe.gpu": "on"}, "sh"))
	if err != nil || !s.GPU {
		t.Errorf("label: %v, %v", s.GPU, err)
	}
	s, _ = Resolve(Options{GPU: "off"}, image(map[string]string{"snowglobe.network": "fetch", "snowglobe.gpu": "on"}, "sh"))
	if s.GPU {
		t.Error("the flag overrides the label")
	}
	s, err = Resolve(Options{GPU: "on"}, image(nil, "sh"))
	if err != nil || !s.GPU || s.Network != "none" || bootNetwork(s) != "gpu" {
		t.Errorf("a GPU without a network boots with a device for the GPU alone: %v %q %q, %v", s.GPU, s.Network, bootNetwork(s), err)
	}
	if _, err := Resolve(Options{GPU: "yes", Network: "fetch"}, image(nil, "sh")); err == nil {
		t.Error("gpu takes on or off")
	}
}

func TestResolveGPUMemory(t *testing.T) {
	s, err := Resolve(Options{GPU: "on"}, image(nil, "sh"))
	if err != nil || s.GPUMemory != 0 {
		t.Errorf("armless's default unless asked: %d, %v", s.GPUMemory, err)
	}
	s, err = Resolve(Options{}, image(map[string]string{"snowglobe.gpu": "on", "snowglobe.gpu-memory": "12288"}, "sh"))
	if err != nil || s.GPUMemory != 12288 {
		t.Errorf("label: %d, %v", s.GPUMemory, err)
	}
	s, _ = Resolve(Options{GPUMemory: 8192}, image(map[string]string{"snowglobe.gpu": "on", "snowglobe.gpu-memory": "12288"}, "sh"))
	if s.GPUMemory != 8192 {
		t.Errorf("the flag overrides the label: %d", s.GPUMemory)
	}
	if _, err := Resolve(Options{GPUMemory: 4096}, image(nil, "sh")); err == nil {
		t.Error("gpu-memory without the GPU")
	}
	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.gpu": "on", "snowglobe.gpu-memory": "lots"}, "sh")); err == nil {
		t.Error("gpu-memory takes a number")
	}
	if p := Page(s, "v"); p.GPUMemoryMB != 8192 {
		t.Errorf("the page's budget: %d", p.GPUMemoryMB)
	}
}

func TestResolveFSWriteLimit(t *testing.T) {
	s, err := Resolve(Options{}, image(nil, "sh"))
	if err != nil || s.FSWriteLimit != 0 || Page(s, "v").FSWriteLimitMB != 0 {
		t.Errorf("the page's default unless asked: %+v, %v", s, err)
	}
	if info := runInfo(t, s); strings.Contains(info, "fs_write_limit_mb") {
		t.Errorf("run.json has a limit nobody asked for: %s", info)
	}
	labels := map[string]string{"snowglobe.fs-write-limit": "4096"}
	if s, err = Resolve(Options{}, image(labels, "sh")); err != nil || s.FSWriteLimit != 4096 {
		t.Errorf("label: %+v, %v", s, err)
	}
	if s, err = Resolve(Options{FSWriteLimit: 512}, image(labels, "sh")); err != nil || s.FSWriteLimit != 512 {
		t.Errorf("the flag overrides the label: %+v, %v", s, err)
	}
	if p := Page(s, "v"); p.FSWriteLimitMB != 512 {
		t.Errorf("the page's limit: %d", p.FSWriteLimitMB)
	}
	if info := runInfo(t, s); !strings.Contains(info, `"fs_write_limit_mb": 512`) {
		t.Errorf("run.json: %s", info)
	}
	if _, err := Resolve(Options{FSWriteLimit: -1}, image(nil, "sh")); err == nil {
		t.Error("a limit below 0")
	}
	for _, bad := range []string{"lots", "0", "-5"} {
		if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.fs-write-limit": bad}, "sh")); err == nil {
			t.Errorf("label %q: fs-write-limit takes a number of MB", bad)
		}
	}
}

func TestResolveMachineOptions(t *testing.T) {
	labels := map[string]string{"snowglobe.machine": `{"jit_threshold":8192}`}
	s, err := Resolve(Options{}, image(labels, "sh"))
	if err != nil || s.Machine == nil || *s.Machine.JITThreshold != 8192 || Page(s, "v").Machine != s.Machine {
		t.Fatalf("label: %+v, %v", s, err)
	}
	if info := runInfo(t, s); !strings.Contains(info, `"jit_threshold": 8192`) {
		t.Errorf("run.json: %s", info)
	}
	if s, err = Resolve(Options{Machine: `{"jit_threshold":512}`}, image(labels, "sh")); err != nil || *s.Machine.JITThreshold != 512 {
		t.Errorf("the flag overrides the label: %+v, %v", s, err)
	}
	if s, err = Resolve(Options{}, image(nil, "sh")); err != nil || s.Machine != nil || strings.Contains(runInfo(t, s), "machine") {
		t.Errorf("armless's defaults unless asked: %+v, %v", s, err)
	}
	if _, err := Resolve(Options{Machine: `{"cpus":4}`}, image(nil, "sh")); err == nil {
		t.Error("only options of a machine's speed")
	}
}

// runInfo is the run.json a build with settings s writes.
func runInfo(t *testing.T, s *Settings) string {
	t.Helper()
	out := t.TempDir()
	if _, err := writeRunInfo(out, Options{}, s, &rootfs.Result{}, 0, 0, "v"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, "run.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestResolveMemoryIsWhatAnArmlessMachineHas(t *testing.T) {
	if _, err := Resolve(Options{Memory: MaxMemoryMB}, image(nil, "sh")); err != nil {
		t.Errorf("%d MB: %v", MaxMemoryMB, err)
	}
	if _, err := Resolve(Options{Memory: MaxMemoryMB + 1}, image(nil, "sh")); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("past armless's RAM: %v", err)
	}
}

func TestResolveTunnels(t *testing.T) {
	labels := map[string]string{"snowglobe.network": "fetch", "snowglobe.tunnels": `["db:5432=wss://proxy/db"]`}
	s, err := Resolve(Options{}, image(labels, "sh"))
	if err != nil || len(s.Tunnels) != 1 || s.Tunnels[0].Host != "db" || s.Tunnels[0].URL != "wss://proxy/db" {
		t.Fatalf("from the label: %+v, %v", s, err)
	}
	s, _ = Resolve(Options{Tunnels: []string{"5432=ws://127.0.0.1:6543", "6379=ws://127.0.0.1:6544"}}, image(labels, "sh"))
	if len(s.Tunnels) != 2 || s.Tunnels[0].Host != "" {
		t.Errorf("flags replace the label: %+v", s.Tunnels)
	}
	if _, err := Resolve(Options{Tunnels: []string{"5432=ws://x"}}, image(nil, "sh")); err == nil {
		t.Error("tunnels without a network are an error")
	}
	if _, err := Resolve(Options{Network: "fetch", Tunnels: []string{"5432=tcp://x"}}, image(nil, "sh")); err == nil {
		t.Error("a tunnel to something other than ws:// or wss:// is an error")
	}
	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.network": "fetch", "snowglobe.tunnels": "db:5432"}, "sh")); err == nil {
		t.Error("the label must be a JSON array")
	}
	if _, err := Resolve(Options{Network: "fetch", Tunnels: []string{"5432=wss://gw/db?token={token}"}}, image(nil, "sh")); err == nil {
		t.Error("a {token} tunnel without a token endpoint is an error")
	}
	s, err = Resolve(Options{Network: "fetch", Tunnels: []string{"5432=wss://gw/db?token={token}"}},
		image(map[string]string{"snowglobe.tunnel-token": "https://gw/token"}, "sh"))
	if err != nil || s.TunnelToken != "https://gw/token" {
		t.Errorf("token endpoint from the label: %q, %v", s.TunnelToken, err)
	}
}

func TestResolveAgentIsOptIn(t *testing.T) {
	s, _ := Resolve(Options{}, image(nil, "sh"))
	if s.Agent || Page(s, "v1").Agent {
		t.Errorf("agent jobs are off unless asked for: %+v", s)
	}
	s, _ = Resolve(Options{}, image(map[string]string{"snowglobe.agent": "true", "snowglobe.agent-exposed-to": `["https://agent.example"]`}, "sh"))
	if !s.Agent || len(s.AgentExposedTo) != 1 || s.AgentExposedTo[0] != "https://agent.example" {
		t.Errorf("labels: %+v", s)
	}
	p := Page(s, "v1.2.3")
	if !p.Agent || p.Version != "v1.2.3" || len(p.AgentExposedTo) != 1 {
		t.Errorf("page: %+v", p)
	}
	// agent-watch: a project directory the agent page shows changes in; absolute, on one line
	if s, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent": "true", "snowglobe.agent-watch": "/root/app"}, "sh")); err != nil || s.AgentWatch != "/root/app" {
		t.Errorf("agent-watch: %q, %v", s.AgentWatch, err)
	}
	// agent-name: the machine's name on the agent page; a plain name, and only for an agent site
	if s, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent": "true", "snowglobe.agent-name": "python"}, "sh")); err != nil || s.AgentName != "python" || Page(s, "v1").Agent != true {
		t.Errorf("agent-name: %q, %v", s.AgentName, err)
	}
	for _, bad := range []string{"Py", "a/b", "../x", "-x"} {
		if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent": "true", "snowglobe.agent-name": bad}, "sh")); err == nil {
			t.Errorf("agent-name %q accepted", bad)
		}
	}
	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent-name": "python"}, "sh")); err == nil {
		t.Errorf("agent-name without agent accepted")
	}
	for _, bad := range []string{"app", "/root/a\npp"} {
		if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent": "true", "snowglobe.agent-watch": bad}, "sh")); err == nil {
			t.Errorf("agent-watch %q accepted", bad)
		}
	}
	s, _ = Resolve(Options{Agent: true, AgentExposedTo: []string{"https://a.example:8443"}}, image(map[string]string{"snowglobe.agent": "false"}, "sh"))
	if !s.Agent || s.AgentExposedTo[0] != "https://a.example:8443" {
		t.Errorf("the flag wins: %+v", s)
	}
	for _, bad := range []Options{
		{AgentExposedTo: []string{"https://a.example"}},                   // without --agent
		{Agent: true, AgentExposedTo: []string{"http://a.example"}},       // not https
		{Agent: true, AgentExposedTo: []string{"https://a.example/path"}}, // not an origin
		{Agent: true, AgentExposedTo: []string{"a.example"}},              // no scheme
	} {
		if _, err := Resolve(bad, image(nil, "sh")); err == nil {
			t.Errorf("%+v should fail", bad)
		}
	}
	if _, err := Resolve(Options{}, image(map[string]string{"snowglobe.agent": "yes please"}, "sh")); err == nil {
		t.Error("a label that isn't a boolean should fail")
	}
}
