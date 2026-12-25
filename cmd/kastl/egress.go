package main

import (
	"context"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/daemon"
	"github.com/kastl-dev/kastl/internal/egress"
	"github.com/kastl-dev/kastl/internal/seed"
	"github.com/kastl-dev/kastl/internal/state"
	"github.com/kastl-dev/kastl/internal/termsafe"
	"github.com/kastl-dev/kastl/internal/vmnet"
)

// egressSetup is what kastl start prepares for the egress proxy (proxy mode): the parts of
// the seed and of the daemon spec.
type egressSetup struct {
	// CA is the certificate (PEM) the guest trusts for the credential hosts.
	CA string
	// Claude is the login of the claude credential for the guest (placeholders).
	Claude *seed.ClaudeLogin
	// Codex is the login of the codex credential for the guest (placeholders).
	Codex *seed.CodexLogin
	// Registries are the container registry logins for the guest (placeholders).
	Registries []seed.RegistryLogin
	// Env are the placeholders of the credentials, by environment variable.
	Env map[string]string
	// Spec is the spec of the proxy process.
	Spec *egress.Spec
	// Sources are where the daemon gets the secrets.
	Sources []daemon.CredentialSource
}

// prepareEgress prepares proxy mode (nil if the VM does not use it): the CA, the spec of
// the proxy and the placeholders. Credential commands run once with the terminal attached,
// so a password manager can ask to be unlocked; their output is not kept. Warnings go to
// warn.
func (w *workspace) prepareEgress(ctx context.Context, interactive bool, warn io.Writer) (*egressSetup, error) {
	if !w.Cfg.Network.InternetEnabled() {
		if len(w.Cfg.Credentials) > 0 {
			_, _ = fmt.Fprintln(warn, "warning: credentials need network.internet; they are not used") // Best effort.
		}
		return nil, nil
	}
	if !w.Cfg.ProxyMode() {
		return nil, nil
	}

	setup := &egressSetup{Env: map[string]string{}}
	spec := &egress.Spec{
		ConnectSocket: w.Paths.EgressConnectSocket(),
		DNSSocket:     w.Paths.EgressDNSSocket(),
		ControlSocket: w.Paths.EgressControlSocket(),
		StatusFile:    w.Paths.EgressStatusFile(),
		DNSServer:     vmnet.NamespaceDNSServer(),
		Hosts:         w.Cfg.Network.InternetHosts,
		TokenDir:      w.Roots.CredentialsDir(),
	}

	var hosts []string
	for _, credential := range w.Cfg.Credentials {
		spec.Credentials = append(spec.Credentials, egress.CredentialFromConfig(credential))
		hosts = append(hosts, credential.Hosts...)
		for _, name := range credential.Env {
			setup.Env[name] = config.Placeholder(credential.Name)
		}
		if credential.RegistryLogin() {
			for _, host := range credential.Hosts {
				setup.Registries = append(setup.Registries, seed.RegistryLogin{
					Host: host, Username: credential.RegistryUsername(), Password: config.Placeholder(credential.Name),
				})
			}
		}
		serverEnv, server, ok := credential.ServerEnv()
		_, userSet := w.Cfg.Env[serverEnv]
		_, taken := setup.Env[serverEnv]
		if ok && !userSet && !taken {
			setup.Env[serverEnv] = server // Not a secret: the server's URL, e.g. for tea.
		}
		if credential.Login() {
			store := egress.NewTokenStore(spec.TokenDir, credential.Service)
			var err error
			if credential.Service == config.ServiceCodex {
				setup.Codex, err = store.SeedCodexLogin(credential.Name)
			} else {
				setup.Claude, err = store.SeedLogin(credential.Name)
			}
			if err != nil {
				return nil, fmt.Errorf("credential %s: %w", credential.Name, err)
			}
			continue
		}
		source, _ := daemon.CredentialSourceFromConfig(credential)
		setup.Sources = append(setup.Sources, source)
		if interactive && len(credential.Command) > 0 {
			err := egress.RunSecretCommandInteractive(ctx, credential)
			if err != nil {
				// The daemon tries again and reports it; the VM can start without it.
				_, _ = fmt.Fprintf(warn, "warning: %v\n", err) // Best effort.
			}
		}
	}
	if len(hosts) > 0 {
		hosts = slices.Compact(slices.Sorted(slices.Values(hosts)))
		spec.CACert, spec.CAKey = w.Paths.EgressCACert(), w.Paths.EgressCAKey()
		ca, err := egress.EnsureCA(spec.CACert, spec.CAKey, hosts)
		if err != nil {
			return nil, err
		}
		setup.CA = string(ca)
	}

	// Test hooks from the host environment (end-to-end tests), never from the config.
	testHosts := os.Getenv(egress.TestHostsEnv)
	if testHosts != "" {
		parsed, err := egress.ParseTestHosts(testHosts)
		if err != nil {
			return nil, err
		}
		spec.TestHosts = parsed
	}
	spec.TestRootCA = os.Getenv(egress.TestRootCAEnv)

	for _, warning := range egressWarnings(w.Cfg) {
		_, _ = fmt.Fprintf(warn, "warning: %s\n", warning) // Best effort.
	}
	setup.Spec = spec
	return setup, nil
}

// egressWarnings points out settings that do not do what they seem to in proxy mode.
func egressWarnings(cfg *config.Config) []string {
	var warnings []string
	if len(cfg.Network.InternetHosts) > 0 {
		policy := egress.Policy{Lists: cfg.Network.InternetHosts}
		var missing []string
		for _, host := range cfg.Network.AllowHosts {
			if !policy.Allowed(host) {
				missing = append(missing, host)
			}
		}
		if len(missing) > 0 {
			warnings = append(warnings, fmt.Sprintf("network.allowPrivate %s: not on the list of network.internet, "+
				"so the VM cannot reach it (add it there too)", strings.Join(missing, ", ")))
		}
		if len(cfg.Network.AllowPrivate) > 0 {
			warnings = append(warnings, "network.allowPrivate addresses: with a list in network.internet only "+
				"host names reach them (the egress proxy connects by name)")
		}
	}
	for _, credential := range cfg.Credentials {
		var tool string
		var preferred []string // environment variables the tool prefers over its login
		switch credential.Service {
		case config.ServiceClaude:
			tool, preferred = "Claude Code", []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN"}
		case config.ServiceCodex:
			tool, preferred = "Codex", []string{"CODEX_API_KEY"}
		}
		for _, name := range preferred {
			_, set := cfg.Env[name]
			if set {
				warnings = append(warnings, fmt.Sprintf("env %s: %s prefers it over the login of credential %s",
					name, tool, credential.Name))
			}
			for _, other := range cfg.Credentials {
				if slices.Contains(other.Resolved().Env, name) {
					warnings = append(warnings, fmt.Sprintf("credential %s sets %s: %s prefers it over the "+
						"login of credential %s (bills the API key instead of the subscription)", other.Name, name, tool, credential.Name))
				}
			}
		}
	}
	return warnings
}

// envOverrides returns the env of the config plus the placeholders of setup (nil: none).
// The override cannot set a credential's variable in env too (config.Override.Apply).
func envOverrides(env map[string]string, setup *egressSetup) map[string]string {
	out := maps.Clone(env)
	if out == nil {
		out = map[string]string{}
	}
	if setup != nil {
		maps.Copy(out, setup.Env)
	}
	return out
}

// maxBlockedLines bounds the blocked hosts kastl status shows.
const maxBlockedLines = 5

// egressStatusLines describes the credentials and host ports (of the running VM, else of
// the config) and, for a running VM (status of its proxy, else nil), the hosts it was
// refused, as lines of kastl status. The status comes from the proxy, which parses what the
// guest sends: its strings are untrusted.
func egressStatusLines(credentials []egress.Credential, hostPorts []int, status *egress.Status, now time.Time) []string {
	var lines []string
	if status != nil {
		for i, blocked := range status.Blocked {
			if i == maxBlockedLines {
				lines = append(lines, fmt.Sprintf("Blocked:   … and %d more", len(status.Blocked)-i))
				break
			}
			lines = append(lines, fmt.Sprintf("Blocked:   %s (%d×, %s ago)", termsafe.Line(blocked.Host), blocked.Count,
				now.Sub(blocked.Last).Round(time.Second)))
		}
	}
	states := map[string]egress.CredentialStatus{}
	if status != nil {
		for _, credential := range status.Credentials {
			states[credential.Name] = credential
		}
	}
	for _, credential := range credentials {
		line := fmt.Sprintf("Inject:    %s → %s", credential.Name, strings.Join(credential.Hosts, ", "))
		if credential.Registry {
			line += " (registry)"
		}
		state, ok := states[credential.Name]
		if ok {
			detail := termsafe.Line(state.State)
			if state.Detail != "" {
				detail += ": " + termsafe.Line(state.Detail)
			}
			if state.Used > 0 {
				detail += fmt.Sprintf(", used %d×", state.Used)
			}
			line += " (" + detail + ")"
		}
		lines = append(lines, line)
	}
	if len(hostPorts) > 0 {
		ports := make([]string, 0, len(hostPorts))
		for _, port := range hostPorts {
			ports = append(ports, strconv.Itoa(port))
		}
		lines = append(lines, fmt.Sprintf("Host port: %s:%s → 127.0.0.1 of this computer",
			seed.HostAlias, strings.Join(ports, ",")))
	}
	return lines
}

// configCredentials returns the credentials of cfg as the egress proxy gets them; none
// without internet (no proxy runs then, prepareEgress warns).
func configCredentials(cfg *config.Config) []egress.Credential {
	if !cfg.Network.InternetEnabled() {
		return nil
	}
	credentials := make([]egress.Credential, 0, len(cfg.Credentials))
	for _, credential := range cfg.Credentials {
		credentials = append(credentials, egress.CredentialFromConfig(credential))
	}
	return credentials
}

// egressFeatures names what needs seed.EgressAgentLevel or seed.RegistryAgentLevel, for
// requireAgentLevel.
const egressFeatures = "network.internet lists, credentials, registry logins or network.hostPorts"

// requireAgentLevel refuses features (described by features, for the message) that need agent
// level needed (seed.*AgentLevel) on a root disk whose guest agent predates them: the agent
// would ignore what it does not know, e.g. start without network, or lack a mode the host
// runs.
func requireAgentLevel(info state.ImageInfo, needed int, features string) error {
	if info.AgentLevel < needed {
		return fmt.Errorf("the root disk was built by an older kastl whose guest agent does not support "+
			"%s: rebuild the image with 'kastl restart --rebuild'", features)
	}
	return nil
}

// oldAgentLoginWarnings returns warnings if the VM uses a login that the guest agent of its
// root disk does not write (completely). Not an error like requireAgentLevel: logging in
// inside the VM still works.
func oldAgentLoginWarnings(info state.ImageInfo, cfg *config.Config) []string {
	if !cfg.Network.InternetEnabled() {
		return nil // Credentials are not used.
	}
	var warnings []string
	for _, credential := range cfg.Credentials {
		var problem string
		switch {
		case credential.Service == config.ServiceClaude && info.AgentLevel < seed.ClaudePlanAgentLevel:
			problem = "does not write the plan into the Claude login, so editors may ask to log in again"
		case credential.Service == config.ServiceCodex && info.AgentLevel < seed.CodexAgentLevel:
			problem = "does not write the Codex login, so every new VM needs 'codex login'"
		default:
			continue
		}
		warnings = append(warnings, fmt.Sprintf("the root disk was built by an older kastl whose guest agent %s: "+
			"rebuild the image with 'kastl restart --rebuild'", problem))
	}
	return warnings
}

// neededAgentLevel returns the agent level the VM needs for the egress features cfg uses
// (from the config alone, so start can check it before running credential commands).
func neededAgentLevel(cfg *config.Config) int {
	proxy := cfg.ProxyMode()
	switch {
	case proxy && slices.ContainsFunc(cfg.Credentials, func(c config.Credential) bool { return c.RegistryLogin() }):
		return seed.RegistryAgentLevel
	case proxy || len(cfg.Network.HostPorts) > 0:
		return seed.EgressAgentLevel
	default:
		return 0
	}
}
