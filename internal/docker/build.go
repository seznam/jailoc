package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"regexp"
	"strings"
	"time"

	controlapi "github.com/moby/buildkit/api/services/control"
	bkclient "github.com/moby/buildkit/client"
	"github.com/moby/buildkit/session"
	"github.com/moby/buildkit/session/secrets/secretsprovider"
	"github.com/moby/buildkit/util/progress/progressui"
	"github.com/moby/moby/api/types/build"
	"github.com/moby/moby/api/types/jsonstream"
	dockerclient "github.com/moby/moby/client"
	"github.com/moby/moby/client/pkg/jsonmessage"

	"github.com/seznam/jailoc/internal/logging"
)

// cleanCachesArg is set to 1 when jailoc builds its own Dockerfiles with the
// classic builder: without cache mounts, their RUN steps remove the caches
// themselves so that they do not end up in the image.
const cleanCachesArg = "JAILOC_CLEAN_CACHES"

// cacheMount matches a RUN cache mount flag together with the line
// continuation that may follow it.
var cacheMount = regexp.MustCompile(`--mount=type=cache\S*[ \t]*(\\\r?\n[ \t]*)?`)

// builderVersion returns BuildKit when the daemon reports it as its builder
// and the classic builder otherwise, e.g. for Docker-compatible APIs that do
// not implement BuildKit.
func builderVersion(ctx context.Context, cli dockerclient.APIClient) (build.BuilderVersion, error) {
	ping, err := cli.Ping(ctx, dockerclient.PingOptions{})
	if err != nil {
		return "", fmt.Errorf("ping Docker daemon: %w", err)
	}
	if ping.BuilderVersion == build.BuilderBuildKit {
		return build.BuilderBuildKit, nil
	}
	slog.Debug("Docker daemon does not report BuildKit, using the classic builder", "builder", ping.BuilderVersion)
	return build.BuilderV1, nil
}

// forBuilder adapts a jailoc Dockerfile with cache mounts to version: the
// classic builder gets the Dockerfile without them and cleanCachesArg in args.
func forBuilder(version build.BuilderVersion, dockerfile []byte, args map[string]*string) []byte {
	if version == build.BuilderBuildKit {
		return dockerfile
	}
	clean := "1"
	args[cleanCachesArg] = &clean
	return cacheMount.ReplaceAll(dockerfile, nil)
}

// requireBuildKit rejects a build with a CA bundle on the classic builder,
// which has no secret mounts to carry the bundle.
func requireBuildKit(version build.BuilderVersion, ca *BuildCA) error {
	if ca != nil && version != build.BuilderBuildKit {
		return errors.New("ca_bundle forwarding into image builds requires BuildKit, which the Docker daemon does not report; enable BuildKit or set ca_bundle = false")
	}
	return nil
}

// imageBuild builds buildCtx with the builder version and shows its progress
// on stderr. A non-nil ca is passed to the build as the BuildKit secret that
// the CA trust steps mount; it needs BuildKit.
func imageBuild(ctx context.Context, cli dockerclient.APIClient, buildCtx io.Reader, version build.BuilderVersion, opts dockerclient.ImageBuildOptions, ca *BuildCA) error {
	if err := ca.ValidateSecretSize(); err != nil {
		return err
	}
	if err := requireBuildKit(version, ca); err != nil {
		return err
	}
	start := time.Now()
	opts.Version = version
	if version == build.BuilderBuildKit {
		// BuildKit resolves base images through a client session, as docker
		// build does; without attachables, registry access is anonymous.
		sess, err := session.NewSession(ctx, "")
		if err != nil {
			return fmt.Errorf("create BuildKit session: %w", err)
		}
		if ca != nil {
			sess.Allow(secretsprovider.FromMap(ca.secrets()))
		}
		dial := func(ctx context.Context, proto string, meta map[string][]string) (net.Conn, error) {
			return cli.DialHijack(ctx, "/session", proto, meta)
		}
		go func() {
			if err := sess.Run(ctx, dial); err != nil {
				slog.Debug("BuildKit session ended", "error", err)
			}
		}()
		defer func() { _ = sess.Close() }()
		opts.SessionID = sess.ID()
	}
	resp, err := cli.ImageBuild(ctx, buildCtx, opts)
	if err != nil {
		return fmt.Errorf("start build: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	display := displayStream
	if version == build.BuilderBuildKit {
		display = func(r io.Reader) error { return displayBuildKitStream(ctx, r) }
	}
	if err := display(resp.Body); err != nil {
		return fmt.Errorf("read build output: %w", err)
	}
	slog.Info("image built", "image", strings.Join(opts.Tags, ","), "duration", time.Since(start).Round(time.Millisecond))
	return nil
}

// displayBuildKitStream renders the BuildKit status updates that the daemon
// sends as moby.buildkit.trace messages like docker build does.
func displayBuildKitStream(ctx context.Context, r io.Reader) error {
	display, err := progressui.NewDisplay(os.Stderr, progressui.AutoMode)
	if err != nil {
		return fmt.Errorf("create build progress display: %w", err)
	}
	// The display redraws stderr until the stream ends; the terminal log
	// stream stays quiet meanwhile. The log file and Tee keep their records.
	defer logging.MuteTerminal()()
	statuses := make(chan *bkclient.SolveStatus)
	finished := map[string]bool{}
	displayDone := make(chan error, 1)
	go func() {
		// The display must drain statuses until the stream ends, even
		// when ctx is canceled.
		_, err := display.UpdateFrom(context.WithoutCancel(ctx), statuses)
		displayDone <- err
	}()
	streamErr := jsonmessage.DisplayJSONMessagesStream(r, io.Discard, 0, false, func(m jsonstream.Message) {
		if m.ID != "moby.buildkit.trace" {
			return
		}
		var data []byte
		if err := json.Unmarshal(*m.Aux, &data); err != nil {
			slog.Debug("decode BuildKit status", "error", err)
			return
		}
		var status controlapi.StatusResponse
		if err := status.UnmarshalVT(data); err != nil {
			slog.Debug("decode BuildKit status", "error", err)
			return
		}
		s := bkclient.NewSolveStatus(&status)
		logBuildSteps(s, finished)
		statuses <- s
	})
	close(statuses)
	displayErr := <-displayDone
	if streamErr != nil {
		return streamErr
	}
	if displayErr != nil {
		return fmt.Errorf("display build progress: %w", displayErr)
	}
	return nil
}

// logBuildSteps logs the build steps of s that finished, each once: finished
// holds the ones already logged.
func logBuildSteps(s *bkclient.SolveStatus, finished map[string]bool) {
	for _, v := range s.Vertexes {
		if v.Completed == nil || finished[v.Digest.String()] {
			continue
		}
		finished[v.Digest.String()] = true
		var d time.Duration
		if v.Started != nil {
			d = v.Completed.Sub(*v.Started).Round(time.Millisecond)
		}
		args := []any{"step", v.Name, "duration", d, "cached", v.Cached}
		if v.Error != "" {
			args = append(args, "error", v.Error)
		}
		slog.Info("build step finished", args...)
	}
}
