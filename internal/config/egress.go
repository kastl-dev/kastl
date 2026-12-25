package config

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Internet is network.internet: true (the default), false, or a list of host patterns the
// VM may reach ("only these hosts"). In YAML it is a boolean or a sequence of strings.
type Internet struct {
	// Enabled is false for internet: false.
	Enabled bool
	// Hosts restricts the internet to these host patterns (see ValidateHostPattern); nil for
	// internet: true. A list implies Enabled.
	Hosts []string
}

// UnmarshalYAML accepts a boolean or a list of host patterns.
func (i *Internet) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var enabled bool
		err := node.Decode(&enabled)
		if err != nil {
			return fmt.Errorf("network.internet: expected true, false or a list of host names, got %q", node.Value)
		}
		*i = Internet{Enabled: enabled}
		return nil
	case yaml.SequenceNode:
		var hosts []string
		err := node.Decode(&hosts)
		if err != nil {
			return fmt.Errorf("network.internet: %w", err)
		}
		if hosts == nil {
			hosts = []string{} // internet: [] allows no host, which is not internet: true.
		}
		*i = Internet{Enabled: true, Hosts: hosts}
		return nil
	default:
		return errors.New("network.internet: expected true, false or a list of host names")
	}
}

// validateInternet checks the host patterns of an internet list.
func validateInternet(field string, internet *Internet) error {
	if internet == nil || internet.Hosts == nil {
		return nil
	}
	if len(internet.Hosts) == 0 {
		return fmt.Errorf("%s: the list of hosts is empty; use internet: false for no internet", field)
	}
	if len(internet.Hosts) > MaxInternetHosts {
		return fmt.Errorf("%s: more than %d hosts", field, MaxInternetHosts)
	}
	total := 0
	for _, host := range internet.Hosts {
		total += len(host)
	}
	if total > MaxInternetHostsLength {
		return fmt.Errorf("%s: the hosts are longer than %d bytes together; use wildcards (*.example.com)",
			field, MaxInternetHostsLength)
	}
	for i, host := range internet.Hosts {
		err := ValidateHostPattern(host)
		if err != nil {
			return fmt.Errorf("%s[%d]: %w", field, i, err)
		}
	}
	return nil
}

// MaxInternetHosts bounds the host patterns of one internet list.
const MaxInternetHosts = 1000

// MaxInternetHostsLength bounds the summed length of the host patterns of one list: the
// egress proxy gets its spec as one command-line argument (Linux: at most 128 KiB, and the
// spec is JSON-encoded twice on the way).
const MaxInternetHostsLength = 32 << 10

// ValidateHostPattern checks a host pattern of network.internet: a host name
// (example.com, matching only itself) or a wildcard *.example.com (matching every name
// below example.com, not example.com itself). Patterns are case-insensitive; IP addresses
// are not allowed (the proxy decides by name, see network.allowPrivate for addresses).
func ValidateHostPattern(pattern string) error {
	name := strings.TrimPrefix(pattern, "*.")
	if strings.Contains(name, "*") {
		return fmt.Errorf("%q: a wildcard is only allowed as the first label (*.example.com)", pattern)
	}
	if !validHostName(strings.ToLower(name)) {
		return fmt.Errorf("%q is not a host name (IP addresses belong in network.allowPrivate)", pattern)
	}
	if name != pattern && !strings.Contains(name, ".") {
		return fmt.Errorf("%q is too wide: a wildcard needs at least two labels after it (*.example.com)", pattern)
	}
	return nil
}

// MatchHostPattern reports whether host matches pattern (see ValidateHostPattern).
// Both are compared case-insensitively; a trailing dot of host is ignored.
func MatchHostPattern(pattern, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	pattern = strings.ToLower(pattern)
	suffix, wildcard := strings.CutPrefix(pattern, "*.")
	if !wildcard {
		return host == pattern
	}
	return strings.HasSuffix(host, "."+suffix)
}

// Credential is a secret of the host that the VM may use without seeing it (local override
// only): the VM gets a placeholder, and kastl's egress proxy replaces it with the secret in
// requests to Hosts. Configured under credentials.<name> of the local override.
type Credential struct {
	// Name is the key of the credential in the override (filled by ParseOverride).
	Name string `yaml:"-"`
	// Service selects a preset (see CredentialServices): its hosts, environment variables
	// and, for claude, the Claude subscription login. Optional.
	Service string `yaml:"service"`
	// Hosts are the host names whose requests get the secret (exact names). Added to the
	// hosts of Service.
	Hosts []string `yaml:"hosts"`
	// Env are environment variables of the VM set to the placeholder. Added to those of
	// Service.
	Env []string `yaml:"env"`
	// Headers are request headers in which the placeholder is replaced, in addition to
	// Authorization and X-Api-Key.
	Headers []string `yaml:"headers"`
	// File is a host file holding the secret (absolute or ~/…), read again every Refresh.
	File string `yaml:"file"`
	// Command is run on the host (no shell) and prints the secret, e.g. [gh, auth, token];
	// run again every Refresh.
	Command []string `yaml:"command"`
	// Refresh is how often File or Command is read again (Go duration, default 1h for
	// commands, 1m for files).
	Refresh string `yaml:"refresh"`
	// Registry logs podman, buildah, skopeo and docker in the VM into the credential's hosts
	// (container registries) with the placeholder as password; the proxy also keeps the
	// registry's own tokens out of the VM. Default: that of the service (gitea: true).
	Registry *bool `yaml:"registry"`
	// Username is sent with the placeholder in registry logins (default kastl; Gitea and
	// GitHub ignore it for tokens).
	Username string `yaml:"username"`
}

// CredentialService is a preset for credentials.<name>.service.
type CredentialService struct {
	// Hosts are the hosts that get the secret.
	Hosts []string
	// Env are the environment variables that get the placeholder.
	Env []string
	// Command is the default source of the secret if neither file nor command is set.
	Command []string
	// ServerEnv is an environment variable set to https://<host> for a credential with one
	// host (self-hosted services whose tools need the server, e.g. tea), unless env sets it.
	ServerEnv string
	// Login marks a service whose secret comes from a login inside the VM (the Claude
	// subscription, the ChatGPT plan of Codex), so it takes no file or command.
	Login bool
	// Registry is the default of Credential.Registry.
	Registry bool
}

// Credential services (CredentialService presets).
const (
	ServiceClaude    = "claude"
	ServiceCodex     = "codex"
	ServiceAnthropic = "anthropic"
	ServiceGitHub    = "github"
	ServiceOpenAI    = "openai"
	ServiceGitea     = "gitea"
)

// CredentialServices returns the presets of credentials.<name>.service.
func CredentialServices() map[string]CredentialService {
	return map[string]CredentialService{
		// The Claude subscription of Claude Code: log in once with /login in a VM; kastl keeps
		// the tokens on the host and the VM only placeholders (see package egress).
		ServiceClaude: {
			Hosts: []string{"api.anthropic.com", "claude.ai", "console.anthropic.com",
				"mcp-proxy.anthropic.com", "platform.claude.com"},
			Login: true,
		},
		// The ChatGPT plan of OpenAI's Codex: log in once with 'codex login' in a VM; the tokens
		// stay on the host like Claude's.
		ServiceCodex:     {Hosts: []string{"auth.openai.com", "chatgpt.com"}, Login: true},
		ServiceAnthropic: {Hosts: []string{"api.anthropic.com"}, Env: []string{"ANTHROPIC_API_KEY"}},
		ServiceGitHub: {
			Hosts:   []string{"github.com", "api.github.com", "uploads.github.com"},
			Env:     []string{"GH_TOKEN", "GITHUB_TOKEN"},
			Command: []string{"gh", "auth", "token"},
		},
		ServiceOpenAI: {Hosts: []string{"api.openai.com"}, Env: []string{"OPENAI_API_KEY"}},
		// Gitea (also Forgejo, Codeberg) is self-hosted: the credential names its server in
		// hosts. The API takes the token in Authorization ("token …" or "Bearer …"), git over
		// HTTPS as the password of Basic credentials. tea reads GITEA_TOKEN only together with
		// GITEA_INSTANCE_URL, set from the one host.
		ServiceGitea: {Env: []string{"GITEA_TOKEN"}, ServerEnv: "GITEA_INSTANCE_URL", Registry: true},
	}
}

// Default refresh intervals of credential sources.
const (
	DefaultCommandRefresh = time.Hour
	DefaultFileRefresh    = time.Minute
	minCredentialRefresh  = 10 * time.Second
)

// credentialNameRe restricts credential names: they appear in placeholders and file names.
var credentialNameRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// MaxCredentials bounds credentials of one override.
const MaxCredentials = 32

// Resolved returns the credential with the hosts, environment variables and default command
// of its service merged in (without duplicates, sorted hosts).
func (c Credential) Resolved() Credential {
	out := c
	out.Hosts = nil
	out.Env = nil
	service, ok := CredentialServices()[c.Service]
	if ok {
		out.Hosts = append(out.Hosts, service.Hosts...)
		out.Env = append(out.Env, service.Env...)
		if c.File == "" && len(c.Command) == 0 && len(service.Command) > 0 {
			out.Command = slices.Clone(service.Command)
		}
	}
	for _, host := range c.Hosts {
		host = strings.ToLower(strings.TrimSuffix(host, "."))
		if !slices.Contains(out.Hosts, host) {
			out.Hosts = append(out.Hosts, host)
		}
	}
	slices.Sort(out.Hosts)
	for _, env := range c.Env {
		if !slices.Contains(out.Env, env) {
			out.Env = append(out.Env, env)
		}
	}
	return out
}

// Login reports whether the secret comes from a login inside the VM (Claude, Codex).
func (c Credential) Login() bool {
	return CredentialServices()[c.Service].Login
}

// RefreshInterval returns how often the source is read again.
func (c Credential) RefreshInterval() time.Duration {
	if c.Refresh != "" {
		interval, err := time.ParseDuration(c.Refresh)
		if err == nil {
			return interval
		}
	}
	if c.File != "" {
		return DefaultFileRefresh
	}
	return DefaultCommandRefresh
}

// validateCredential checks credentials.<name> (already Resolved).
func validateCredential(c Credential) error {
	field := "credentials." + c.Name
	if !credentialNameRe.MatchString(c.Name) || len(c.Name) > 40 {
		return fmt.Errorf("%s: invalid name: use lowercase letters, digits and single '-', at most 40 characters", field)
	}
	if c.Service != "" {
		_, ok := CredentialServices()[c.Service]
		if !ok {
			return fmt.Errorf("%s.service: unknown service %q (known: %s)", field, c.Service,
				strings.Join(slices.Sorted(maps.Keys(CredentialServices())), ", "))
		}
	}
	if len(c.Hosts) == 0 && c.Service != "" {
		return fmt.Errorf("%s.hosts: service %s needs the host names of your server, e.g. hosts: [git.example.com]", field, c.Service)
	}
	if len(c.Hosts) == 0 {
		return fmt.Errorf("%s: no hosts: set hosts or a service", field)
	}
	for _, host := range c.Hosts {
		if strings.Contains(host, "*") || !validHostName(host) {
			return fmt.Errorf("%s.hosts: %q is not a host name (no wildcards: the secret goes only to exact names)", field, host)
		}
	}
	for _, env := range c.Env {
		if !envKeyRe.MatchString(env) {
			return fmt.Errorf("%s.env: invalid environment variable name %q", field, env)
		}
	}
	for _, header := range c.Headers {
		if !headerNameRe.MatchString(header) {
			return fmt.Errorf("%s.headers: invalid header name %q", field, header)
		}
	}
	if c.Username != "" && !registryUsernameRe.MatchString(c.Username) {
		return fmt.Errorf("%s.username: %q is not a valid user name (letters, digits and . _ - @ $ +)", field, c.Username)
	}
	if c.Login() && c.RegistryLogin() {
		return fmt.Errorf("%s.registry: service %s is no container registry", field, c.Service)
	}
	if c.Login() {
		if c.File != "" || len(c.Command) > 0 {
			return fmt.Errorf("%s: service %s takes no file or command: log in inside the VM (/login in Claude Code, codex login)", field, c.Service)
		}
		if len(c.Env) > 0 {
			return fmt.Errorf("%s.env: service %s sets no environment variables (the tool would prefer them over the subscription login)", field, c.Service)
		}
	} else {
		switch {
		case c.File != "" && len(c.Command) > 0:
			return fmt.Errorf("%s: set either file or command, not both", field)
		case c.File == "" && len(c.Command) == 0:
			return fmt.Errorf("%s: no secret: set file or command", field)
		case c.File != "" && !filepath.IsAbs(c.File) && !strings.HasPrefix(c.File, "~/"):
			return fmt.Errorf("%s.file: %q must be absolute or start with ~/", field, c.File)
		case len(c.Command) > 0 && c.Command[0] == "":
			return fmt.Errorf("%s.command: the program is empty", field)
		}
		if len(c.Env) == 0 && len(c.Headers) == 0 && !c.RegistryLogin() {
			// Without either, nothing in the VM can carry the placeholder.
			return fmt.Errorf("%s: set env (the variables that get the placeholder) or registry: true", field)
		}
	}
	if c.Refresh != "" {
		interval, err := time.ParseDuration(c.Refresh)
		if err != nil {
			return fmt.Errorf("%s.refresh: %w", field, err)
		}
		if interval < minCredentialRefresh {
			return fmt.Errorf("%s.refresh: at least %s", field, minCredentialRefresh)
		}
	}
	return nil
}

// registryUsernameRe matches user names of registry logins (no ":", which ends the user name
// in Basic credentials).
var registryUsernameRe = regexp.MustCompile(`^[A-Za-z0-9._@$+-]{1,64}$`)

// headerNameRe matches HTTP header names (tokens).
var headerNameRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,64}$")

// MaxHostPorts bounds network.hostPorts (ranges expanded).
const MaxHostPorts = 256

// validateHostPorts checks network.hostPorts of the local override.
func validateHostPorts(ports Ports) error {
	if len(ports) > MaxHostPorts {
		return fmt.Errorf("network.hostPorts: more than %d ports", MaxHostPorts)
	}
	for i, port := range ports {
		err := validatePort("network.hostPorts", port)
		if err != nil {
			return err
		}
		if slices.Contains(ports[:i], port) {
			return fmt.Errorf("network.hostPorts: duplicate port %d", port)
		}
	}
	return nil
}

// Placeholder returns what the VM sees instead of the secret of the credential name. Names
// contain no "_", so no placeholder contains another (the proxy finds them as substrings).
func Placeholder(name string) string {
	return "kastl_" + name + "_placeholder"
}

// ProxyMode reports whether the VM's internet goes through kastl's egress proxy: with an
// internet list (in the repository config or the override) or credentials. Without
// internet the VM has no network at all.
func (c *Config) ProxyMode() bool {
	return c.Network.InternetEnabled() && (len(c.Network.InternetHosts) > 0 || len(c.Credentials) > 0)
}

// ServerEnv returns the environment variable and value (https://<host>) that name the
// server of a credential of a self-hosted service, if its service has one and the
// credential (Resolved) exactly one host.
func (c Credential) ServerEnv() (string, string, bool) {
	name := CredentialServices()[c.Service].ServerEnv
	if name == "" || len(c.Hosts) != 1 {
		return "", "", false
	}
	return name, "https://" + c.Hosts[0], true
}

// RegistryLogin reports whether the VM is logged into the credential's hosts as container
// registries (Registry, else the default of the service).
func (c Credential) RegistryLogin() bool {
	if c.Registry != nil {
		return *c.Registry
	}
	return CredentialServices()[c.Service].Registry
}

// DefaultRegistryUsername is the user name of registry logins without Username.
const DefaultRegistryUsername = "kastl"

// RegistryUsername returns the user name of registry logins.
func (c Credential) RegistryUsername() string {
	if c.Username != "" {
		return c.Username
	}
	return DefaultRegistryUsername
}
