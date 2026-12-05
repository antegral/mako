package daemon

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode"

	acp "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	ompSkillTimeout     = 9 * time.Second
	ompSkillOutputLimit = 2 << 20
	ompSkillSettings    = `{"marketplace":{"autoUpdate":"off"},"telemetry":{"otlpExportEnabled":false},"gc":{"autoCompress":false},"disabledProviders":["apple","ollama","llama.cpp","lm-studio"]}`
	ompSkillDeadProxy   = "http://127.0.0.1:0"
)

func (d *Daemon) listPrelaunchSkills(ctx context.Context, r *protocol.ListCommands) (*protocol.Commands, error) {
	const name = "omp"
	// Direct SSH has no ACP host; never probe the local installation for it.
	if r.GetAgent() != name || !d.local(r.GetNodeId()) {
		return &protocol.Commands{}, nil
	}
	configured := d.agents()
	a, ok := agentspec.Lookup(name, configured)
	if !ok || !a.IsACP() {
		return &protocol.Commands{}, nil
	}
	transport, err := a.ACP.EffectiveTransport()
	if err != nil {
		return nil, err
	}
	if transport != agentspec.ACPTransportStdio {
		return &protocol.Commands{}, nil
	}

	project := expandHome(strings.TrimSpace(r.GetProject()))
	if !filepath.IsAbs(project) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		project = filepath.Join(home, project)
	}
	project, err = filepath.Abs(project)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		if real, err := filepath.EvalSymlinks(project); err == nil && strings.EqualFold(real, project) {
			project = real
		}
	}
	if err := safeexec.CheckDir(project); err != nil {
		return nil, err
	}
	launch, err := agentspec.ResolveWith(name, r.GetProfile(), nil, nil, agentspec.ResolveOptions{WorkDir: project}, configured)
	if err != nil {
		return nil, err
	}
	p := launch.Command[0]
	ext := strings.ToLower(filepath.Ext(p))
	if !filepath.IsAbs(p) || !isNative(name, p) || (runtime.GOOS == "windows" && (ext == ".cmd" || ext == ".bat")) {
		return nil, errors.New("OMP skill discovery requires a native omp executable")
	}

	home, err := d.withSandboxHome(name, &launch)
	if err != nil {
		return nil, err
	}
	var dir string
	var box *sandbox.Spec
	if launch.Sandbox != "" {
		spec, cleanup, err := d.newSandbox("omp-skills-"+newSessionID(), name, launch.Sandbox, []string{project}, home, &launch.Launch)
		if err != nil {
			return nil, err
		}
		defer cleanup()
		box, dir = spec, spec.Temp
	} else {
		dir, err = os.MkdirTemp("", "mako-omp-skills-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(dir)
	}
	settings := filepath.Join(dir, "settings.yml")
	if err := os.WriteFile(settings, []byte(ompSkillSettings), 0o600); err != nil {
		return nil, err
	}
	argv := append([]string{p}, ompSkillFlags(launch.Command[1:])...)
	// Some OMP versions create an ACP session manager even with --no-session.
	// Keep its files, if any, out of the user's session history.
	argv = append(argv, "--config="+settings, "--session-dir="+filepath.Join(dir, "sessions"), "--mode", "acp",
		"--allow-home", "--no-session", "--no-tools", "--no-extensions", "--no-lsp", "--no-title", "--offline")
	if box != nil {
		argv, err = sandbox.Command(*box, argv)
		if err != nil {
			return nil, err
		}
	}
	return probeOMPSkillCommands(ctx, launch.Dir, argv, ompSkillEnv(launch.Env))
}

func ompSkillFlags(configured []string) []string {
	var out []string
	for i := 0; i < len(configured); i++ {
		flag, value, inline := strings.Cut(configured[i], "=")
		switch flag {
		case "--":
			return out
		case "--no-skills":
			out = append(out, flag)
		case "--profile", "--config", "--skills":
			if !inline && i+1 < len(configured) && !strings.HasPrefix(configured[i+1], "-") {
				i++
				value = configured[i]
			}
			if value != "" && !strings.HasPrefix(value, "-") && !secretref.IsRef(value) {
				out = append(out, flag+"="+value)
			}
		}
	}
	return out
}

func ompSkillEnv(configured map[string]string) []string {
	// Pass discovery paths, not agent credentials, startup hooks, or an
	// environment supplied by the caller. Metadata never resolves secret refs.
	var env []string
	for _, key := range strings.Fields("HOME USERPROFILE HOMEDRIVE HOMEPATH APPDATA LOCALAPPDATA XDG_CONFIG_HOME XDG_DATA_HOME XDG_CACHE_HOME XDG_STATE_HOME PI_CONFIG_DIR PI_CONFIG_FILES PI_CODING_AGENT_DIR OMP_PROFILE PI_PROFILE TMPDIR TMP TEMP") {
		value, ok := configured[key]
		if !ok {
			value, ok = os.LookupEnv(key)
		}
		if ok && !secretref.IsRef(value) {
			env = append(env, key+"="+value)
		}
	}
	// A native installation may have an env shebang. Relative PATH entries
	// would resolve an interpreter from the project chosen by the caller.
	var path []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if filepath.IsAbs(dir) {
			path = append(path, dir)
		}
	}
	return append(env, "PATH="+strings.Join(path, string(os.PathListSeparator)),
		"HTTP_PROXY="+ompSkillDeadProxy, "HTTPS_PROXY="+ompSkillDeadProxy, "ALL_PROXY="+ompSkillDeadProxy,
		"NO_PROXY=mako-skill-probe.invalid", "OTEL_SDK_DISABLED=true")
}

type ompSkillUpdate struct {
	session  acp1.SessionID
	commands []acp1.AvailableCommand
}

type ompSkillClient struct {
	acp1.UnimplementedClient
	updates chan ompSkillUpdate
}

func (c ompSkillClient) SessionUpdate(_ context.Context, n *acp1.SessionNotification) error {
	if u, ok := n.Update.Variant().(acp1.SessionUpdateAvailableCommandsUpdate); ok {
		select {
		case c.updates <- ompSkillUpdate{session: n.SessionID, commands: u.AvailableCommands}:
		default:
		}
	}
	return nil
}

func probeOMPSkillCommands(ctx context.Context, cwd string, argv, env []string) (*protocol.Commands, error) {
	ctx, cancel := context.WithTimeout(ctx, ompSkillTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = cwd, env
	prepareACPCommand(cmd)
	cmd.Cancel = func() error {
		killACPProcessGroup(cmd.Process.Pid, nil, 0)
		return nil
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	defer stdout.Close()
	if err := safeexec.Start(cmd); err != nil {
		return nil, fmt.Errorf("start OMP skill discovery: %w", err)
	}
	updates := make(chan ompSkillUpdate, 4)
	transport := acp.NewStdioTransport(io.LimitReader(stdout, ompSkillOutputLimit), stdin)
	conn := acp1.ConnectAgent(ctx, transport, func(*acp1.ClientSideConnection) acp1.Client {
		return ompSkillClient{updates: updates}
	}, acp.WithShutdownTimeout(250*time.Millisecond))
	defer func() {
		cancel()
		_ = stdout.Close()
		_ = stdin.Close()
		_ = conn.Close()
		_ = cmd.Wait()
	}()

	init, err := conn.Initialize(ctx, &acp1.InitializeRequest{ProtocolVersion: acp1.ProtocolVersion})
	if err != nil || init.ProtocolVersion != acp1.ProtocolVersion {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OMP skill discovery could not initialize ACP")
	}
	session, err := conn.NewSession(ctx, &acp1.NewSessionRequest{Cwd: cwd, MCPServers: []acp1.MCPServer{}})
	if err != nil || session.SessionID == "" {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("OMP skill discovery could not open an ephemeral ACP session")
	}
	for {
		select {
		case update := <-updates:
			if update.session == session.SessionID {
				return ompSkillCommands(update.commands), nil
			}
		case <-conn.Done():
			return nil, errors.New("OMP closed ACP without publishing a skill catalog")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func ompSkillCommands(commands []acp1.AvailableCommand) *protocol.Commands {
	out := &protocol.Commands{}
	for _, c := range commands {
		command := strings.TrimPrefix(c.Name, "/")
		name, skill := strings.CutPrefix(command, "skill:")
		if !skill || name == "" || strings.ContainsFunc(name, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r)
		}) {
			continue
		}
		var args string
		if input := c.GetInput(); input != nil {
			args = input.Hint
		}
		out.Commands = append(out.Commands, &protocol.Command{Name: command, Description: c.Description, Args: args, Source: "skill"})
	}
	return out
}
