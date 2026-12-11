package itest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	emu "oddparts.dev/unifi-emu"
	"oddparts.dev/unifi-emu/internal/dockerhost"
)

// repoRoot is the checkout root, relative to this package. The emulator image
// builds from there, and the evidence directory sits there so a failed run
// leaves it in the same place whichever package ran it.
const repoRoot = ".."

const (
	defaultClassicImage = "ghcr.io/oddparts/unifi-network:sim"
	defaultUOSImage     = "ghcr.io/oddparts/unifi-os-server:seeded"
	// Network 11 ships only inside UniFi OS Server 6. Pinned by digest:
	// the tag slides with each release candidate.
	defaultNetwork11Image = "ghcr.io/oddparts/unifi-os-server:6.0.21-rc-seeded" +
		"@sha256:7311cdf67992168d9d5352ec423e9d5fe4306dba1ae1395ea6ff3e5283d07891"
)

type itestImages struct {
	classic   string
	uos       string
	network11 string
	emulator  string
}

func loadITestImages() itestImages {
	return itestImages{
		classic:   envOrDefault("UNIFI_EMU_ITEST_CLASSIC_IMAGE", defaultClassicImage),
		uos:       envOrDefault("UNIFI_EMU_ITEST_UOS_IMAGE", defaultUOSImage),
		network11: envOrDefault("UNIFI_EMU_ITEST_NETWORK11_IMAGE", defaultNetwork11Image),
		emulator:  os.Getenv("UNIFI_EMU_ITEST_EMULATOR_IMAGE"),
	}
}

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func evidenceDir(testName string) string {
	var normalized strings.Builder
	underscore := false
	for _, r := range strings.ToLower(testName) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			normalized.WriteRune(r)
			underscore = false
			continue
		}
		if !underscore && normalized.Len() > 0 {
			normalized.WriteByte('_')
			underscore = true
		}
	}
	return filepath.Join(repoRoot, "tmp", "itest", strings.Trim(normalized.String(), "_"))
}

// discoverDockerHost finds the daemon the docker CLI would use, then falls
// back to colima's default socket for a colima host with no context set.
func discoverDockerHost(getenv func(string) string, home string, socketExists func(string) bool) (string, error) {
	ep, err := dockerhost.Resolve(getenv, home)
	if err != nil {
		return "", err
	}
	if ep.Host != "" {
		return ep.Host, nil
	}
	colima := filepath.Join(home, ".colima", "default", "docker.sock")
	if socketExists(colima) {
		return "unix://" + colima, nil
	}
	return "", nil
}

func writeJSON(path string, value any) error {
	body, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, body, 0o644)
}

func classicContainerRequest(networkName, image string) testcontainers.ContainerRequest {
	return testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{"8443/tcp"},
		Networks:     []string{networkName},
		NetworkAliases: map[string][]string{
			networkName: {"controller"},
		},
		WaitingFor: wait.ForHealthCheck().
			WithPollInterval(time.Second).
			WithStartupTimeout(5 * time.Minute),
	}
}

func uosContainerRequest(networkName, image string) testcontainers.ContainerRequest {
	return testcontainers.ContainerRequest{
		Image:        image,
		ExposedPorts: []string{"443/tcp"},
		Networks:     []string{networkName},
		NetworkAliases: map[string][]string{
			networkName: {"controller"},
		},
		WaitingFor: wait.ForHealthCheck().
			WithPollInterval(time.Second).
			WithStartupTimeout(10 * time.Minute),
		HostConfigModifier: applyUOSHostConfig,
	}
}

// baseEmulatorRequest builds the container request common to every launch
// mode: the shared network, the -inform command, and the emulator image
// (built from the checkout unless a prebuilt one is selected).
func baseEmulatorRequest(networkName string, images itestImages, informURL string) testcontainers.ContainerRequest {
	request := testcontainers.ContainerRequest{
		Networks: []string{networkName},
		Cmd:      []string{"-inform", informURL},
	}
	if images.emulator == "" {
		request.FromDockerfile = testcontainers.FromDockerfile{
			Context:    repoRoot,
			Dockerfile: "Containerfile",
			Repo:       "unifi-emu-itest",
			Tag:        strings.ReplaceAll(networkName, "_", "-"),
			BuildArgs:  emulatorBuildArgs(runtime.GOARCH),
		}
	} else {
		request.Image = images.emulator
	}
	return request
}

// itestMACBase and itestIPBase pin the emulator's SIM_MODELS expansion so the
// caller can predict each device's MAC (base + index + 1). They match the
// emulator's own defaults but are set explicitly to keep the contract local.
const (
	itestMACBase = "00:27:22:e0:00:00"
	itestIPBase  = "192.168.1.100"
)

// emulatorModelsRequest launches the emulator from a terse SIM_MODELS list,
// exercising the CLI's model-list selector and MAC/IP auto-expansion end to
// end. SIM_DEVICES would bypass both.
func emulatorModelsRequest(networkName string, images itestImages, informURL, modelsCSV string) testcontainers.ContainerRequest {
	request := baseEmulatorRequest(networkName, images, informURL)
	request.Env = map[string]string{
		"SIM_MODELS":   modelsCSV,
		"SIM_MAC_BASE": itestMACBase,
		"SIM_IP_BASE":  itestIPBase,
	}
	return request
}

// flagsExpress reports whether every field this spec sets has a matching
// single-device CLI flag. Add a DeviceSpec field with no flag and this
// returns false, which routes the spec to SIM_DEVICES rather than losing it.
func flagsExpress(spec emu.DeviceSpec) bool {
	return spec.FWCaps == nil && len(spec.SSIDs) == 0 && spec.Ports == 0
}

func emulatorContainerRequest(
	networkName string,
	images itestImages,
	informURL string,
	specs []emu.DeviceSpec,
) testcontainers.ContainerRequest {
	request := baseEmulatorRequest(networkName, images, informURL)

	// One device goes through the CLI flags, which is the point: it
	// exercises the single-device path end to end. But the flags cannot
	// express every spec field, and a field they drop is dropped in
	// silence -- a test then runs green having measured the default
	// instead of what it asked for. Anything the flags cannot carry
	// takes the SIM_DEVICES route instead.
	if len(specs) == 1 && flagsExpress(specs[0]) {
		spec := specs[0]
		request.Cmd = append(request.Cmd,
			"-mac", spec.MAC,
			"-model", spec.Model,
			"-ip", spec.IP,
		)
		if spec.Type != "" {
			request.Cmd = append(request.Cmd, "-type", spec.Type)
		}
		if spec.ModelDisplay != "" {
			request.Cmd = append(request.Cmd, "-model-display", spec.ModelDisplay)
		}
		if spec.Version != "" {
			request.Cmd = append(request.Cmd, "-version", spec.Version)
		}
		if spec.Name != "" {
			request.Cmd = append(request.Cmd, "-name", spec.Name)
		}
		return request
	}

	encoded, err := json.Marshal(specs)
	if err != nil {
		panic("marshal static integration device specs: " + err.Error())
	}
	request.Env = map[string]string{"SIM_DEVICES": string(encoded)}
	return request
}

// emulatorAdoptRequest launches the emulator with its own adoption switched
// on, so the container drives the fleet to connected and the test issues no
// adopt of its own.
//
// adoptURL is the controller's API port on the shared container network —
// a different port from the inform URL, and the one thing adoption needs
// that informing does not.
func emulatorAdoptRequest(
	networkName string,
	images itestImages,
	informURL string,
	specs []emu.DeviceSpec,
	adoptURL, user, password string,
) testcontainers.ContainerRequest {
	request := emulatorContainerRequest(networkName, images, informURL, specs)
	// A single-device fleet rides on the command line and leaves Env unset;
	// a multi-device one already holds SIM_DEVICES, which must survive.
	if request.Env == nil {
		request.Env = map[string]string{}
	}
	request.Env["SIM_ADOPT"] = "1"
	request.Env["SIM_ADOPT_URL"] = adoptURL
	request.Env["SIM_ADOPT_USERNAME"] = user
	request.Env["SIM_ADOPT_PASSWORD"] = password
	return request
}

func emulatorBuildArgs(goarch string) map[string]*string {
	buildPlatform := "linux/" + goarch
	targetOS := "linux"
	targetArch := goarch
	return map[string]*string{
		"BUILDPLATFORM": &buildPlatform,
		"TARGETOS":      &targetOS,
		"TARGETARCH":    &targetArch,
	}
}

func applyUOSHostConfig(cfg *container.HostConfig) {
	cfg.CgroupnsMode = container.CgroupnsModeHost
	cfg.Binds = []string{"/sys/fs/cgroup:/sys/fs/cgroup:rw"}
	cfg.CapDrop = []string{"ALL"}
	cfg.CapAdd = []string{
		"SYS_ADMIN", "NET_ADMIN", "NET_RAW", "NET_BIND_SERVICE",
		"DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "CHOWN",
		"SETUID", "SETGID", "KILL", "SYS_CHROOT", "SYS_PTRACE",
		"SYS_RESOURCE", "AUDIT_WRITE", "MKNOD",
		// UniFi OS Server 6 needs SETPCAP and the unconfined AppArmor
		// profile below to boot. 5.x runs the same either way. Both come
		// from the image's org.unifi-containers.runtime label.
		"SETPCAP",
	}
	cfg.SecurityOpt = []string{"apparmor=unconfined"}
	cfg.Tmpfs = map[string]string{
		"/run":               "exec",
		"/run/lock":          "",
		"/tmp":               "exec",
		"/var/lib/journal":   "",
		"/var/opt/unifi/tmp": "size=64m",
	}
}

func TestLoadITestImagesUsesOverrides(t *testing.T) {
	t.Setenv("UNIFI_EMU_ITEST_CLASSIC_IMAGE", "example/classic:test")
	t.Setenv("UNIFI_EMU_ITEST_UOS_IMAGE", "example/uos:test")
	t.Setenv("UNIFI_EMU_ITEST_NETWORK11_IMAGE", "example/network11:test")
	t.Setenv("UNIFI_EMU_ITEST_EMULATOR_IMAGE", "example/emu:test")

	got := loadITestImages()
	want := itestImages{
		classic:   "example/classic:test",
		uos:       "example/uos:test",
		network11: "example/network11:test",
		emulator:  "example/emu:test",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loadITestImages() = %#v, want %#v", got, want)
	}
}

func TestLoadITestImagesUsesDefaults(t *testing.T) {
	t.Setenv("UNIFI_EMU_ITEST_CLASSIC_IMAGE", "")
	t.Setenv("UNIFI_EMU_ITEST_UOS_IMAGE", "")
	t.Setenv("UNIFI_EMU_ITEST_NETWORK11_IMAGE", "")
	t.Setenv("UNIFI_EMU_ITEST_EMULATOR_IMAGE", "")

	got := loadITestImages()
	if got.classic != "ghcr.io/oddparts/unifi-network:sim" {
		t.Fatalf("classic image = %q", got.classic)
	}
	if got.uos != "ghcr.io/oddparts/unifi-os-server:seeded" {
		t.Fatalf("UOS image = %q", got.uos)
	}
	if !strings.Contains(got.network11, "6.0.21-rc-seeded@sha256:") {
		t.Fatalf("Network 11 image = %q, want the pinned 6.0.21 RC digest", got.network11)
	}
	if got.emulator != "" {
		t.Fatalf("emulator image = %q, want source build", got.emulator)
	}
}

func TestApplyUOSHostConfig(t *testing.T) {
	cfg := new(container.HostConfig)
	applyUOSHostConfig(cfg)

	if string(cfg.CgroupnsMode) != "host" {
		t.Fatalf("cgroup namespace = %q, want host", cfg.CgroupnsMode)
	}
	wantBinds := []string{"/sys/fs/cgroup:/sys/fs/cgroup:rw"}
	if !reflect.DeepEqual(cfg.Binds, wantBinds) {
		t.Fatalf("binds = %#v, want %#v", cfg.Binds, wantBinds)
	}
	wantDrop := []string{"ALL"}
	if !reflect.DeepEqual([]string(cfg.CapDrop), wantDrop) {
		t.Fatalf("cap drop = %#v, want %#v", cfg.CapDrop, wantDrop)
	}
	wantAdd := []string{
		"SYS_ADMIN", "NET_ADMIN", "NET_RAW", "NET_BIND_SERVICE",
		"DAC_OVERRIDE", "DAC_READ_SEARCH", "FOWNER", "CHOWN",
		"SETUID", "SETGID", "KILL", "SYS_CHROOT", "SYS_PTRACE",
		"SYS_RESOURCE", "AUDIT_WRITE", "MKNOD", "SETPCAP",
	}
	if !reflect.DeepEqual([]string(cfg.CapAdd), wantAdd) {
		t.Fatalf("cap add = %#v, want %#v", cfg.CapAdd, wantAdd)
	}
	wantSecurity := []string{"apparmor=unconfined"}
	if !reflect.DeepEqual(cfg.SecurityOpt, wantSecurity) {
		t.Fatalf("security opts = %#v, want %#v", cfg.SecurityOpt, wantSecurity)
	}
	wantTmpfs := map[string]string{
		"/run":               "exec",
		"/run/lock":          "",
		"/tmp":               "exec",
		"/var/lib/journal":   "",
		"/var/opt/unifi/tmp": "size=64m",
	}
	if !reflect.DeepEqual(cfg.Tmpfs, wantTmpfs) {
		t.Fatalf("tmpfs = %#v, want %#v", cfg.Tmpfs, wantTmpfs)
	}
}
