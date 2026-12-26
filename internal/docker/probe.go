package docker

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/network"
	dockerclient "github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

const probeSeparator = "___PROBE_SEP___"

// ProbeResult holds the structured outcome of an in-container DNS probe.
type ProbeResult struct {
	Mode        string   `json:"mode"`                  // "exec" or "ephemeral"
	Container   string   `json:"container,omitempty"`   // target container name/ID in exec mode
	Image       string   `json:"image,omitempty"`       // image used in ephemeral mode
	Network     string   `json:"network,omitempty"`     // network used in ephemeral mode
	Nameservers []string `json:"nameservers,omitempty"` // nameservers read from container /etc/resolv.conf
	Output      string   `json:"output,omitempty"`      // trimmed lookup output
	Skipped     bool     `json:"skipped,omitempty"`
	SkipReason  string   `json:"skip_reason,omitempty"`
}

// EphemeralProbeOptions configures an ephemeral container DNS probe.
type EphemeralProbeOptions struct {
	Images    []string
	Network   string
	Domain    string
	AllowPull bool
}

// MonitorClient defines Docker daemon and container probe operations used by
// the connectivity monitor. *RealClient implements this interface.
type MonitorClient interface {
	Ping(ctx context.Context) (string, error)
	ExecDNSProbe(ctx context.Context, containerName, domain string) (ProbeResult, error)
	RunEphemeralDNSProbe(ctx context.Context, opts EphemeralProbeOptions) (ProbeResult, error)
}

var _ MonitorClient = (*RealClient)(nil)

// Ping checks Docker daemon reachability and returns the daemon API version.
func (r *RealClient) Ping(ctx context.Context) (string, error) {
	ping, err := r.cli.Ping(ctx)
	if err != nil {
		return "", fmt.Errorf("docker ping failed: %w", err)
	}
	return ping.APIVersion, nil
}

// ExecDNSProbe executes a DNS resolution probe inside an existing running container.
func (r *RealClient) ExecDNSProbe(ctx context.Context, containerName, domain string) (ProbeResult, error) {
	res := ProbeResult{
		Mode:      "exec",
		Container: containerName,
	}

	info, err := r.cli.ContainerInspect(ctx, containerName)
	if err != nil {
		return res, fmt.Errorf("inspecting probe container %q: %w", containerName, err)
	}
	if info.State == nil || !info.State.Running {
		return res, fmt.Errorf("probe container %q is not running", containerName)
	}

	execCfg := container.ExecOptions{
		Cmd:          buildProbeCmd(domain),
		AttachStdout: true,
		AttachStderr: true,
	}
	execCreated, err := r.cli.ContainerExecCreate(ctx, containerName, execCfg)
	if err != nil {
		return res, fmt.Errorf("creating exec in %q: %w", containerName, err)
	}

	attach, err := r.cli.ContainerExecAttach(ctx, execCreated.ID, container.ExecAttachOptions{})
	if err != nil {
		return res, fmt.Errorf("attaching exec in %q: %w", containerName, err)
	}
	defer attach.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, attach.Reader); err != nil {
		return res, fmt.Errorf("reading exec output from %q: %w", containerName, err)
	}

	inspect, err := r.cli.ContainerExecInspect(ctx, execCreated.ID)
	if err != nil {
		return res, fmt.Errorf("inspecting exec exit code in %q: %w", containerName, err)
	}

	res.Nameservers, res.Output = parseProbeOutput(stdout.String())
	if inspect.ExitCode != 0 {
		errDetail := strings.TrimSpace(stderr.String())
		if errDetail == "" {
			errDetail = res.Output
		}
		return res, fmt.Errorf("in-container DNS lookup failed (exit %d): %s", inspect.ExitCode, truncateOutput(errDetail, 240))
	}

	return res, nil
}

// RunEphemeralDNSProbe creates a short-lived container to test container DNS
// resolution and removes it immediately afterwards. It never pulls an image
// unless opts.AllowPull is explicitly true.
func (r *RealClient) RunEphemeralDNSProbe(ctx context.Context, opts EphemeralProbeOptions) (ProbeResult, error) {
	res := ProbeResult{
		Mode:    "ephemeral",
		Network: opts.Network,
	}

	if len(opts.Images) == 0 {
		res.Skipped = true
		res.SkipReason = "no probe images configured"
		return res, nil
	}

	selectedImg, err := r.selectProbeImage(ctx, opts.Images, opts.AllowPull)
	if err != nil {
		return res, err
	}
	if selectedImg == "" {
		res.Skipped = true
		res.SkipReason = fmt.Sprintf(
			"no locally cached probe image (%s); pull one or enable -monitor-docker-pull",
			strings.Join(opts.Images, ", "),
		)
		return res, nil
	}
	res.Image = selectedImg

	ctrCfg := &container.Config{
		Image:        selectedImg,
		Cmd:          buildProbeCmd(opts.Domain),
		AttachStdout: true,
		AttachStderr: true,
	}
	var hostCfg *container.HostConfig
	var netCfg *network.NetworkingConfig
	if opts.Network != "" {
		hostCfg = &container.HostConfig{
			NetworkMode: container.NetworkMode(opts.Network),
		}
		netCfg = &network.NetworkingConfig{
			EndpointsConfig: map[string]*network.EndpointSettings{
				opts.Network: {},
			},
		}
	}

	created, err := r.cli.ContainerCreate(ctx, ctrCfg, hostCfg, netCfg, nil, "")
	if err != nil {
		return res, fmt.Errorf("creating ephemeral probe container (%s): %w", selectedImg, err)
	}

	defer func() {
		rmCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.cli.ContainerRemove(rmCtx, created.ID, container.RemoveOptions{Force: true})
	}()

	statusCh, errCh := r.cli.ContainerWait(ctx, created.ID, container.WaitConditionNotRunning)
	if err := r.cli.ContainerStart(ctx, created.ID, container.StartOptions{}); err != nil {
		return res, fmt.Errorf("starting ephemeral probe container (%s): %w", selectedImg, err)
	}

	var exitCode int64
	select {
	case err := <-errCh:
		if err != nil {
			return res, fmt.Errorf("waiting for ephemeral probe container: %w", err)
		}
	case status := <-statusCh:
		exitCode = status.StatusCode
		if status.Error != nil && status.Error.Message != "" {
			return res, fmt.Errorf("ephemeral probe container error: %s", status.Error.Message)
		}
	case <-ctx.Done():
		return res, fmt.Errorf("ephemeral probe container timed out: %w", ctx.Err())
	}

	logReader, err := r.cli.ContainerLogs(ctx, created.ID, container.LogsOptions{
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		return res, fmt.Errorf("reading ephemeral probe container logs: %w", err)
	}
	defer logReader.Close()

	var stdout, stderr bytes.Buffer
	if _, err := stdcopy.StdCopy(&stdout, &stderr, logReader); err != nil {
		return res, fmt.Errorf("demuxing ephemeral probe logs: %w", err)
	}

	res.Nameservers, res.Output = parseProbeOutput(stdout.String())
	if exitCode != 0 {
		errDetail := strings.TrimSpace(stderr.String())
		if errDetail == "" {
			errDetail = res.Output
		}
		return res, fmt.Errorf("ephemeral container DNS lookup failed (exit %d): %s", exitCode, truncateOutput(errDetail, 240))
	}

	return res, nil
}

func (r *RealClient) selectProbeImage(ctx context.Context, images []string, allowPull bool) (string, error) {
	for _, img := range images {
		_, _, err := r.cli.ImageInspectWithRaw(ctx, img)
		if err == nil {
			return img, nil
		}
		if !dockerclient.IsErrNotFound(err) {
			return "", fmt.Errorf("inspecting local image %q: %w", img, err)
		}
	}

	if !allowPull {
		return "", nil
	}

	target := images[0]
	rc, err := r.cli.ImagePull(ctx, target, image.PullOptions{})
	if err != nil {
		return "", fmt.Errorf("pulling probe image %q: %w", target, err)
	}
	defer rc.Close()
	_, _ = io.Copy(io.Discard, rc)
	return target, nil
}

func buildProbeCmd(domain string) []string {
	script := `if [ -r /etc/resolv.conf ]; then cat /etc/resolv.conf; fi
echo "` + probeSeparator + `"
if command -v nslookup >/dev/null 2>&1; then
  nslookup "$1"
elif command -v getent >/dev/null 2>&1; then
  getent hosts "$1"
elif command -v dig >/dev/null 2>&1; then
  out=$(dig +short "$1") && [ -n "$out" ] && printf '%s\n' "$out"
elif command -v host >/dev/null 2>&1; then
  host "$1"
else
  echo "no DNS lookup tool (nslookup/getent/dig/host) found in container" >&2
  exit 127
fi`
	return []string{"sh", "-c", script, "_", domain}
}

func parseProbeOutput(raw string) (nameservers []string, lookupOutput string) {
	parts := strings.SplitN(raw, probeSeparator, 2)
	resolvSection := parts[0]
	for _, line := range strings.Split(resolvSection, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "nameserver" {
			nameservers = append(nameservers, fields[1])
		}
	}
	if len(parts) == 2 {
		lookupOutput = truncateOutput(strings.TrimSpace(parts[1]), 240)
	}
	return nameservers, lookupOutput
}

func truncateOutput(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
