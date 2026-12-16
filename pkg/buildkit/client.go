package buildkit

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/buildkit/client/connhelper"
	"github.com/moby/buildkit/client/llb"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// Client wraps a BuildKit client with zero-config discovery (BUILDKIT_HOST or Docker Engine /grpc hijack).
type Client struct {
	bk  *bkclient.Client
	out io.Writer
}

// Options configures the BuildKit client connection.
type Options struct {
	Addr      string
	ProgressW io.Writer
}

// New creates a connected BuildKit client. If Addr and BUILDKIT_HOST are empty,
// it automatically connects to the local Docker Engine's embedded BuildKit daemon
// via HTTP Upgrade hijack over DOCKER_HOST (defaulting to unix:///var/run/docker.sock).
func New(ctx context.Context, opts Options) (*Client, error) {
	w := opts.ProgressW
	if w == nil {
		w = os.Stderr
	}

	addr := opts.Addr
	if addr == "" {
		addr = os.Getenv("BUILDKIT_HOST")
	}

	if addr != "" {
		var bkOpts []bkclient.ClientOpt
		if strings.Contains(addr, "://") && !strings.HasPrefix(addr, "unix://") && !strings.HasPrefix(addr, "tcp://") {
			ch, err := connhelper.GetConnectionHelper(addr)
			if err != nil {
				return nil, fmt.Errorf("buildkit connhelper for %q: %w", addr, err)
			}
			if ch != nil {
				bkOpts = append(bkOpts, bkclient.WithContextDialer(ch.ContextDialer))
				addr = ""
			}
		}
		bk, err := bkclient.New(ctx, addr, bkOpts...)
		if err != nil {
			return nil, fmt.Errorf("connect buildkit %q: %w", addr, err)
		}
		return &Client{bk: bk, out: w}, nil
	}

	dockerHost := os.Getenv("DOCKER_HOST")
	if dockerHost == "" {
		dockerHost = "unix:///var/run/docker.sock"
	}

	bkOpts := []bkclient.ClientOpt{
		bkclient.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return dockerDialHijack(ctx, dockerHost, "/grpc", "h2c", nil)
		}),
		bkclient.WithSessionDialer(func(ctx context.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return dockerDialHijack(ctx, dockerHost, "/session", proto, http.Header(meta))
		}),
	}
	bk, err := bkclient.New(ctx, "", bkOpts...)
	if err != nil {
		return nil, fmt.Errorf("connect docker buildkit (%s): %w", dockerHost, err)
	}
	return &Client{bk: bk, out: w}, nil
}

// Close releases the BuildKit client connection.
func (c *Client) Close() error {
	if c.bk != nil {
		return c.bk.Close()
	}
	return nil
}

func dockerDialHijack(ctx context.Context, dockerHost, endpoint, proto string, headers http.Header) (net.Conn, error) {
	u, err := url.Parse(dockerHost)
	if err != nil {
		return nil, fmt.Errorf("parse DOCKER_HOST %q: %w", dockerHost, err)
	}
	var network, address string
	switch u.Scheme {
	case "unix":
		network = "unix"
		address = u.Path
	case "tcp":
		network = "tcp"
		address = u.Host
	default:
		return nil, fmt.Errorf("unsupported DOCKER_HOST scheme %q", u.Scheme)
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, fmt.Errorf("dial %s://%s: %w", network, address, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker"+endpoint, nil)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", proto)
	for k, vals := range headers {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}

	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("write hijack request to %s: %w", endpoint, err)
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read hijack response from %s: %w", endpoint, err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, fmt.Errorf("docker hijack %s returned HTTP %d: %s", endpoint, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r io.Reader
}

func (b *bufferedConn) Read(p []byte) (int, error) {
	return b.r.Read(p)
}

// SolveOptions controls export targets and cache configuration.
type SolveOptions struct {
	Platform   ocispecs.Platform
	CacheFrom  []string
	CacheTo    []string
	LocalDirs  map[string]string
}

// SolveToLocalDir evaluates an LLB state and writes the resulting filesystem to destDir.
func (c *Client) SolveToLocalDir(ctx context.Context, st llb.State, destDir string, opts SolveOptions) error {
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return fmt.Errorf("create output dir %s: %w", destDir, err)
	}
	solveOpt := bkclient.SolveOpt{
		LocalDirs: opts.LocalDirs,
		Exports: []bkclient.ExportEntry{
			{
				Type:      bkclient.ExporterLocal,
				OutputDir: destDir,
			},
		},
	}
	return c.solve(ctx, st, solveOpt, opts)
}

// SolveToTar evaluates an LLB state and writes its filesystem as a tarball to destTar.
func (c *Client) SolveToTar(ctx context.Context, st llb.State, destTar string, opts SolveOptions) error {
	if err := os.MkdirAll(filepath.Dir(destTar), 0o755); err != nil {
		return fmt.Errorf("create parent dir for %s: %w", destTar, err)
	}
	f, err := os.Create(destTar)
	if err != nil {
		return fmt.Errorf("create tar %s: %w", destTar, err)
	}
	defer f.Close()

	solveOpt := bkclient.SolveOpt{
		LocalDirs: opts.LocalDirs,
		Exports: []bkclient.ExportEntry{
			{
				Type: bkclient.ExporterTar,
				Output: func(_ map[string]string) (io.WriteCloser, error) {
					return nopWriteCloser{f}, nil
				},
			},
		},
	}
	return c.solve(ctx, st, solveOpt, opts)
}

// OCIImageConfig holds optional OCI image metadata applied when exporting an OCI image.
type OCIImageConfig struct {
	Labels     map[string]string
	Env        []string
	Entrypoint []string
	Cmd        []string
	Arch       string
	OS         string
}

// SolveToOCI evaluates an LLB state and writes an OCI image layout (dir or .oci.tar) or pushes to a registry.
// It uses BuildKit's native OCI exporter when available and falls back to assembling an OCI layout tarball
// via go-containerregistry when running against Docker Engine without the containerd image store.
func (c *Client) SolveToOCI(ctx context.Context, st llb.State, target string, cfg OCIImageConfig, push bool, opts SolveOptions) error {
	if cfg.OS == "" {
		cfg.OS = "linux"
	}
	if cfg.Arch == "" {
		cfg.Arch = "amd64"
	}

	// Build a temporary rootfs tar from BuildKit (universally supported by both standalone buildkitd
	// and Docker Engine's embedded BuildKit), then package into a standards-compliant OCI image with
	// go-containerregistry so labels (e.g. containers.bootc=1) and manifests are guaranteed across engines.
	tmpDir, err := os.MkdirTemp("", "ib-oci-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	layerTar := filepath.Join(tmpDir, "rootfs.tar")
	if err := c.SolveToTar(ctx, st, layerTar, opts); err != nil {
		return fmt.Errorf("solve rootfs tar for OCI: %w", err)
	}

	layer, err := tarball.LayerFromFile(layerTar)
	if err != nil {
		return fmt.Errorf("create OCI layer from tar: %w", err)
	}

	img, err := mutate.AppendLayers(empty.Image, layer)
	if err != nil {
		return fmt.Errorf("append OCI layer: %w", err)
	}

	cf, err := img.ConfigFile()
	if err != nil {
		return fmt.Errorf("get OCI config file: %w", err)
	}
	cf = cf.DeepCopy()
	cf.OS = cfg.OS
	cf.Architecture = cfg.Arch
	if cf.Config.Labels == nil {
		cf.Config.Labels = map[string]string{}
	}
	for k, v := range cfg.Labels {
		cf.Config.Labels[k] = v
	}
	if len(cfg.Env) > 0 {
		cf.Config.Env = cfg.Env
	}
	if len(cfg.Entrypoint) > 0 {
		cf.Config.Entrypoint = cfg.Entrypoint
	}
	if len(cfg.Cmd) > 0 {
		cf.Config.Cmd = cfg.Cmd
	}

	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		return fmt.Errorf("set OCI config file: %w", err)
	}

	if push {
		ref, err := name.ParseReference(target)
		if err != nil {
			return fmt.Errorf("parse OCI ref %q: %w", target, err)
		}
		if err := remote.Write(ref, img, remote.WithContext(ctx)); err != nil {
			return fmt.Errorf("push OCI image %q: %w", target, err)
		}
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}

	// If target ends with .tar or .oci.tar, write a docker/OCI tarball; otherwise write an OCI layout directory.
	if strings.HasSuffix(target, ".tar") {
		tagName := "image-builder.x-k8s.io/local:latest"
		if tagVal, ok := cfg.Labels["org.opencontainers.image.title"]; ok && tagVal != "" {
			tagName = fmt.Sprintf("image-builder.x-k8s.io/%s:latest", sanitizeTag(tagVal))
		}
		tag, err := name.NewTag(tagName)
		if err != nil {
			return err
		}
		if err := tarball.WriteToFile(target, tag, img); err != nil {
			return fmt.Errorf("write OCI tar %s: %w", target, err)
		}
		// Write sidecar config JSON for fast inspection.
		if b, err := json.MarshalIndent(cf, "", "  "); err == nil {
			_ = os.WriteFile(target+".config.json", b, 0o644)
		}
		return nil
	}

	p, err := layout.Write(target, empty.Index)
	if err != nil {
		return fmt.Errorf("init OCI layout %s: %w", target, err)
	}
	if err := p.AppendImage(img); err != nil {
		return fmt.Errorf("append image to OCI layout %s: %w", target, err)
	}
	return nil
}

func (c *Client) solve(ctx context.Context, st llb.State, solveOpt bkclient.SolveOpt, opts SolveOptions) error {
	var marshalOpts []llb.ConstraintsOpt
	if opts.Platform.OS != "" || opts.Platform.Architecture != "" {
		marshalOpts = append(marshalOpts, llb.Platform(opts.Platform))
	}
	def, err := st.Marshal(ctx, marshalOpts...)
	if err != nil {
		return fmt.Errorf("marshal LLB: %w", err)
	}

	for _, cf := range opts.CacheFrom {
		solveOpt.CacheImports = append(solveOpt.CacheImports, bkclient.CacheOptionsEntry{
			Type:  "registry",
			Attrs: map[string]string{"ref": cf},
		})
	}
	for _, ct := range opts.CacheTo {
		solveOpt.CacheExports = append(solveOpt.CacheExports, bkclient.CacheOptionsEntry{
			Type:  "registry",
			Attrs: map[string]string{"ref": ct, "mode": "max"},
		})
	}

	ch := make(chan *bkclient.SolveStatus)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		seen := map[string]bool{}
		logsByVertex := map[string]*strings.Builder{}
		for st := range ch {
			for _, l := range st.Logs {
				key := l.Vertex.String()
				b, ok := logsByVertex[key]
				if !ok {
					b = &strings.Builder{}
					logsByVertex[key] = b
				}
				b.Write(l.Data)
			}
			for _, v := range st.Vertexes {
				key := v.Digest.String()
				if v.Completed != nil && !seen[key] {
					seen[key] = true
					tag := "DONE"
					if v.Cached {
						tag = "CACHED"
					}
					if v.Error != "" {
						tag = "ERROR"
					}
					fmt.Fprintf(c.out, "[buildkit] [%s] %s\n", tag, v.Name)
					if v.Error != "" {
						if b, ok := logsByVertex[key]; ok && b.Len() > 0 {
							fmt.Fprintf(c.out, "%s\n", strings.TrimSpace(b.String()))
						}
					}
				}
			}
		}
	}()

	_, err = c.bk.Solve(ctx, def, solveOpt, ch)
	wg.Wait()
	if err != nil {
		return fmt.Errorf("buildkit solve: %w", err)
	}
	return nil
}

// EvaluateImage returns a minimal helper to verify an LLB state can be marshaled cleanly in unit tests.
func MarshalDef(ctx context.Context, st llb.State, arch string) (*llb.Definition, error) {
	if arch == "" {
		arch = "amd64"
	}
	return st.Marshal(ctx, llb.Platform(ocispecs.Platform{OS: "linux", Architecture: arch}))
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func sanitizeTag(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	return strings.Trim(b.String(), "-.")
}

// Ensure v1.Image interface is referenced cleanly.
var _ v1.Image = empty.Image
