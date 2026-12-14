package config

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	t.Setenv("KASTL_TEST_HOME", "/home/tester")

	tests := []struct {
		name    string
		input   string
		check   func(t *testing.T, cfg *Config)
		wantErr string
	}{
		{
			name:  "defaults",
			input: "name: proj\n",
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, DefaultContainerfile, cfg.Build.Containerfile)
				assert.Equal(t, DefaultCPUs, cfg.VM.CPUs)
				assert.Equal(t, DefaultMemory, cfg.VM.Memory)
				assert.True(t, cfg.Network.InternetEnabled())
				assert.Zero(t, cfg.SSH.Port, "0 = allocated automatically per VM")
				assert.GreaterOrEqual(t, DerivePort("proj"), sshPortBase)
				assert.Less(t, DerivePort("proj"), sshPortBase+sshPortRange)
			},
		},
		{
			name: "full config with comments and variables",
			input: `
# comment
name: proj
vm:
  cpus: 4
  memory: 8G
network:
  internet: false
  forwardPorts: [8080]
env:
  HOME_COPY: ${localEnv:KASTL_TEST_HOME}
run:
  onStart: [echo, hi there]
  onCreate: go mod download
`,
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, 4, cfg.VM.CPUs)
				assert.False(t, cfg.Network.InternetEnabled())
				assert.Equal(t, Ports{8080}, cfg.Network.ForwardPorts)
				assert.Equal(t, "${localEnv:KASTL_TEST_HOME}", cfg.Env["HOME_COPY"], "host variables must not leak into the VM")
				assert.Equal(t, "echo 'hi there'", cfg.Run.OnStart.ShellString())
				assert.Equal(t, "go mod download", cfg.Run.OnCreate.ShellString())
			},
		},
		{
			name:    "missing name",
			input:   ``,
			wantErr: "name is required",
		},
		{
			name:    "invalid name",
			input:   `name: a b`,
			wantErr: "invalid name",
		},
		{
			name:    "name too long for an ID suffix",
			input:   "name: " + strings.Repeat("a", 124) + "\n",
			wantErr: "longer than 123 characters",
		},
		{
			name:    "uppercase name is no valid image name",
			input:   "name: MyProj\n",
			wantErr: "lowercase",
		},
		{
			name:  "longest name",
			input: "name: " + strings.Repeat("a", 123) + "\n",
			check: func(t *testing.T, cfg *Config) {
				assert.Len(t, cfg.Name, 123)
			},
		},
		{
			name:    "invalid memory",
			input:   "name: p\nvm:\n  memory: lots\n",
			wantErr: "vm.memory",
		},
		{
			name:    "invalid forward port",
			input:   "name: p\nnetwork:\n  forwardPorts: [70000]\n",
			wantErr: "invalid port",
		},
		{
			name:    "forward port conflicts with ssh port",
			input:   "name: p\nssh:\n  port: 2222\nnetwork:\n  forwardPorts: [2222]\n",
			wantErr: "conflicts",
		},
		{
			name:    "duplicate forward port",
			input:   "name: p\nnetwork:\n  forwardPorts: [8080, 8080]\n",
			wantErr: "duplicate port 8080",
		},
		{
			name:    "forward of guest sshd",
			input:   "name: p\nnetwork:\n  forwardPorts: [22]\n",
			wantErr: "guest sshd",
		},
		{
			name:    "ssh user with ssh_config injection",
			input:   "name: p\nssh:\n  user: \"root\\n  ProxyCommand touch /tmp/pwned\"\n",
			wantErr: "ssh.user",
		},
		{
			name:    "ssh user with space",
			input:   "name: p\nssh:\n  user: \"kastl ProxyCommand=x\"\n",
			wantErr: "ssh.user",
		},
		{
			name:    "ssh user starting with dash",
			input:   "name: p\nssh:\n  user: -oProxyCommand=x\n",
			wantErr: "ssh.user",
		},
		{
			name:    "invalid command type",
			input:   "name: p\nrun:\n  onStart:\n    a: b\n",
			wantErr: "string or a list",
		},
		{
			name:    "host commands are not supported",
			input:   "name: p\ninitializeCommand: rm -rf ~\n",
			wantErr: "initializeCommand",
		},
		{
			name:    "unknown key",
			input:   "name: p\nmemroy: 8G\n",
			wantErr: "memroy",
		},
		{
			name:  "allowPrivate in the repository config",
			input: "name: p\nnetwork:\n  allowPrivate: [Git.Example.Com, 10.1.2.3, 192.168.1.0/24]\n",
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, []netip.Prefix{netip.MustParsePrefix("10.1.2.3/32"), netip.MustParsePrefix("192.168.1.0/24")}, cfg.Network.AllowPrivate)
				assert.Equal(t, []string{"git.example.com"}, cfg.Network.AllowHosts)
			},
		},
		{
			name:    "allowPrivate too wide in the repository config",
			input:   "name: p\nnetwork:\n  allowPrivate: [0.0.0.0/0]\n",
			wantErr: `network.allowPrivate[0]: "0.0.0.0/0" is too wide (at most /8)`,
		},
		{
			name:    "allowPrivate with terminal escape is quoted",
			input:   "name: p\nnetwork:\n  allowPrivate: [\"\\e]52;c;eA==\\a\"]\n",
			wantErr: `"\x1b]52;c;eA==\a" is neither`,
		},
		{
			name:    "unknown key with terminal escape is neutralized",
			input:   "name: p\n\"\\e[2J\\e]52;c;eA==\\a\": 1\n",
			wantErr: "␛[2J␛]52;c;eA==␇",
		},
		{
			name:  "valid env names and multi-line value",
			input: "name: p\nenv:\n  _A1: x\n  PATH_EXTRA: \"a\\nb\"\n",
			check: func(t *testing.T, cfg *Config) {
				assert.Equal(t, "a\nb", cfg.Env["PATH_EXTRA"])
			},
		},
		{
			name:    "env key with equals sign",
			input:   "name: p\nenv:\n  A=B: x\n",
			wantErr: `invalid variable name "A=B"`,
		},
		{
			name:    "env key starting with digit",
			input:   "name: p\nenv:\n  1A: x\n",
			wantErr: "invalid variable name",
		},
		{
			name:    "env key with escape sequence",
			input:   "name: p\nenv:\n  \"\\e[31mX\": x\n",
			wantErr: `invalid variable name "\x1b[31mX"`,
		},
		{
			name:    "env value with NUL",
			input:   "name: p\nenv:\n  A: \"x\\0\"\n",
			wantErr: "env.A: value must not contain NUL",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			tt.check(t, cfg)
		})
	}
}

func TestParseSize(t *testing.T) {
	tests := []struct {
		input   string
		want    int64
		wantErr bool
	}{
		{input: "512", want: 512},
		{input: "1K", want: 1024},
		{input: "512M", want: 512 << 20},
		{input: "8g", want: 8 << 30},
		{input: "2T", want: 2 << 40},
		{input: "0G", wantErr: true},
		{input: "8GB", wantErr: true},
		{input: "", wantErr: true},
		{input: "99999999999T", wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := ParseSize(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestCommand(t *testing.T) {
	tests := []struct {
		name      string
		input     string
		wantShell string
	}{
		{
			name:      "string form",
			input:     "name: p\nrun:\n  onStart: make all\n",
			wantShell: "make all",
		},
		{
			name:      "array form with quoting",
			input:     "name: p\nrun:\n  onStart: [rm, -rf, \"it's here\"]\n",
			wantShell: `rm -rf 'it'\''s here'`,
		},
		{
			name:  "unset",
			input: "name: p\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			require.NoError(t, err)
			assert.Equal(t, tt.wantShell, cfg.Run.OnStart.ShellString())
			assert.Equal(t, tt.wantShell == "", cfg.Run.OnStart.Empty())
		})
	}
}

func TestFindWorkspace(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	require.NoError(t, os.MkdirAll(nested, 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, File), []byte("name: p\n"), 0o644))

	got, err := FindWorkspace(nested)
	require.NoError(t, err)
	assert.Equal(t, root, got)

	_, err = FindWorkspace(t.TempDir())
	assert.Error(t, err)
}

func TestPathErrorsAreNeutralized(t *testing.T) {
	ws := t.TempDir()
	outside := filepath.Join(t.TempDir(), "\x1b]52;c;eA==\a")
	require.NoError(t, os.MkdirAll(filepath.Join(ws, Dir), 0o755))
	require.NoError(t, os.MkdirAll(outside, 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, Dir, "escape")))
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, "mnt")))

	tests := []struct {
		name    string
		resolve func(cfg *Config) error
		wantErr string
		wantIs  error
	}{
		{
			name: "context symlink target",
			resolve: func(cfg *Config) error {
				cfg.Build.Context = "escape"
				_, err := cfg.ContextPath(ws)
				return err
			},
			wantErr: "outside the workspace",
		},
		{
			name: "missing containerfile keeps the error chain",
			resolve: func(cfg *Config) error {
				cfg.Build.Containerfile = "\x1b[2Jmissing"
				_, err := cfg.ContainerfilePath(ws)
				return err
			},
			wantErr: "missing",
			wantIs:  os.ErrNotExist,
		},
		{
			name: "mount source symlink target",
			resolve: func(cfg *Config) error {
				_, err := cfg.MountSource(ws, Mount{Source: "mnt"}, nil)
				return err
			},
			wantErr: "outside the workspace",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.resolve(&Config{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.NotContains(t, err.Error(), "\x1b")
			assert.NotContains(t, err.Error(), "\a")
			if tt.wantIs != nil {
				assert.ErrorIs(t, err, tt.wantIs)
			}
		})
	}
}

func TestBuildPaths(t *testing.T) {
	ws := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, Dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, Dir, "Containerfile"), []byte("FROM x\n"), 0o644))
	require.NoError(t, os.Symlink(outside, filepath.Join(ws, Dir, "escape")))
	require.NoError(t, os.Symlink(filepath.Join(outside, "Containerfile"), filepath.Join(ws, Dir, "Evilfile")))
	require.NoError(t, os.WriteFile(filepath.Join(outside, "Containerfile"), []byte("FROM x\n"), 0o644))

	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)

	tests := []struct {
		name          string
		input         string
		wantFile      string
		wantContext   string
		wantFileErr   bool
		wantContextEr bool
	}{
		{
			name:        "defaults",
			input:       "name: p\n",
			wantFile:    filepath.Join(realWS, Dir, "Containerfile"),
			wantContext: filepath.Join(realWS, Dir),
		},
		{
			name:        "workspace root as context",
			input:       "name: p\nbuild:\n  context: ..\n",
			wantFile:    filepath.Join(realWS, Dir, "Containerfile"),
			wantContext: realWS,
		},
		{
			name:          "symlinked context outside workspace",
			input:         "name: p\nbuild:\n  context: escape\n",
			wantFile:      filepath.Join(realWS, Dir, "Containerfile"),
			wantContextEr: true,
		},
		{
			name:        "symlinked containerfile outside workspace",
			input:       "name: p\nbuild:\n  containerfile: Evilfile\n",
			wantFileErr: true,
			wantContext: filepath.Join(realWS, Dir),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.input))
			require.NoError(t, err)

			file, err := cfg.ContainerfilePath(ws)
			if tt.wantFileErr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantFile, file)
			}

			context, err := cfg.ContextPath(ws)
			if tt.wantContextEr {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.wantContext, context)
			}
		})
	}
}

func TestParseRejectsEscapingBuildPaths(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "context parent of workspace", input: "name: p\nbuild:\n  context: ../..\n"},
		{name: "absolute context", input: "name: p\nbuild:\n  context: /home/user\n"},
		{name: "containerfile outside", input: "name: p\nbuild:\n  containerfile: ../../x\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			require.Error(t, err)
			assert.Contains(t, err.Error(), "inside the workspace")
		})
	}
}

func TestParseRejectsGitBuildPaths(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{name: "context is .git", input: "name: p\nbuild:\n  context: ../.git\n", wantErr: "build.context"},
		{name: "context inside .git", input: "name: p\nbuild:\n  context: ../.git/hooks\n", wantErr: "build.context"},
		{name: "context in nested .git", input: "name: p\nbuild:\n  context: ../sub/.git\n", wantErr: "build.context"},
		{name: "containerfile in .git", input: "name: p\nbuild:\n  containerfile: ../.git/config\n", wantErr: "build.containerfile"},
		{name: "kernel in .git", input: "name: p\nvm:\n  kernel: .git/vmlinux\n", wantErr: "vm.kernel"},
		// Case-insensitive filesystems resolve these to .git.
		{name: "context in .GIT", input: "name: p\nbuild:\n  context: ../.GIT\n", wantErr: "build.context"},
		{name: "kernel in .Git", input: "name: p\nvm:\n  kernel: sub/.Git/vmlinux\n", wantErr: "vm.kernel"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse([]byte(tt.input))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
			assert.Contains(t, err.Error(), "inside a .git directory")
		})
	}

	_, err := Parse([]byte("name: p\nbuild:\n  context: ../.github\n"))
	assert.NoError(t, err, "only the exact name .git is protected")
}

func TestBuildPathsRejectSymlinksIntoGit(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, ".git", "hooks"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, ".git", "config"), []byte("[core]\n"), 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, Dir), 0o755))
	require.NoError(t, os.Symlink(filepath.Join("..", ".git"), filepath.Join(ws, Dir, "ctx")))
	require.NoError(t, os.Symlink(filepath.Join("..", ".git", "config"), filepath.Join(ws, Dir, "Containerfile")))
	require.NoError(t, os.Symlink(filepath.Join(".git", "config"), filepath.Join(ws, "vmlinux")))

	cfg, err := Parse([]byte("name: p\nbuild:\n  context: ctx\nvm:\n  kernel: vmlinux\n"))
	require.NoError(t, err, "the symlinks are only resolved when used")

	_, err = cfg.ContextPath(ws)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inside a .git directory")

	_, err = cfg.ContainerfilePath(ws)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inside a .git directory")

	_, err = cfg.KernelPath(ws)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "inside a .git directory")
}

func TestSampleConfig(t *testing.T) {
	// Keeps .kastl/config.sample.yaml in sync with the config schema.
	data, err := os.ReadFile(filepath.Join("..", "..", Dir, "config.sample.yaml"))
	require.NoError(t, err)

	cfg, err := Parse(data)
	require.NoError(t, err)
	assert.Equal(t, "myproject", cfg.Name)
	assert.Len(t, cfg.Mounts, 3)
	assert.False(t, cfg.Run.OnCreate.Empty())
	assert.False(t, cfg.Run.OnStart.Empty())
	assert.False(t, cfg.VM.Nested, "the sample shows the default")
}

func TestParseNested(t *testing.T) {
	tests := []struct {
		name string
		yaml string
		want bool
	}{
		{name: "default off", yaml: "name: p\n", want: false},
		{name: "enabled", yaml: "name: p\nvm:\n  nested: true\n", want: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tt.yaml))
			require.NoError(t, err)
			assert.Equal(t, tt.want, cfg.VM.Nested)
		})
	}

	_, err := Parse([]byte("name: p\nvm:\n  nested: maybe\n"))
	assert.Error(t, err)
}

func TestValidateUser(t *testing.T) {
	tests := []struct {
		name    string
		user    string
		wantErr bool
	}{
		{name: "simple", user: "dev"},
		{name: "with digits and dash", user: "build-user_2"},
		{name: "underscore start", user: "_svc"},
		{name: "empty", user: "", wantErr: true},
		{name: "newline", user: "a\nb", wantErr: true},
		{name: "tab", user: "a\tb", wantErr: true},
		{name: "digit start", user: "1dev", wantErr: true},
		{name: "too long", user: "a234567890123456789012345678901234", wantErr: true},
		{name: "percent token", user: "%d", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateUser(tt.user)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestValidateName(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "simple", input: "proj"},
		{name: "clone suffix", input: "proj-2"},
		{name: "dots and underscores", input: "my.proj_v2"},
		{name: "double underscore", input: "a__b"},
		{name: "several dashes", input: "a--b"},
		{name: "digit start", input: "2proj"},
		{name: "maximum length", input: strings.Repeat("a", 128)},
		{name: "empty", input: "", wantErr: true},
		{name: "uppercase", input: "MyProj", wantErr: true},
		{name: "double dot", input: "a..b", wantErr: true},
		{name: "trailing dot", input: "proj.", wantErr: true},
		{name: "trailing dash", input: "proj-", wantErr: true},
		{name: "leading dash", input: "-proj", wantErr: true},
		{name: "leading dot", input: ".proj", wantErr: true},
		{name: "mixed separators", input: "a_.b", wantErr: true},
		{name: "triple underscore", input: "a___b", wantErr: true},
		{name: "path separator", input: "a/b", wantErr: true},
		{name: "parent directory", input: "..", wantErr: true},
		{name: "space", input: "a b", wantErr: true},
		{name: "too long", input: strings.Repeat("a", 129), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateName(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestResolveInsideNoGitByIdentity checks the identity comparison with the workspace's .git,
// which catches what names miss (another letter case on a case-insensitive filesystem, a
// bind mount). A symlinked workspace .git stands in for such an alias here.
func TestResolveInsideNoGitByIdentity(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "repo-store"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "repo-store", "config"), []byte("[core]\n"), 0o644))
	require.NoError(t, os.Symlink("repo-store", filepath.Join(ws, ".git")))

	_, err := resolveInsideNoGit(ws, filepath.Join(ws, "repo-store", "config"))
	require.ErrorContains(t, err, "inside the workspace's .git directory")

	require.NoError(t, os.WriteFile(filepath.Join(ws, "vmlinux"), nil, 0o644))
	got, err := resolveInsideNoGit(ws, filepath.Join(ws, "vmlinux"))
	require.NoError(t, err)
	realWS, err := filepath.EvalSymlinks(ws)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(realWS, "vmlinux"), got)
}

func TestBuildPathsRejectWritableMounts(t *testing.T) {
	ws := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(ws, Dir), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(ws, "out", "ctx"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "out", "Containerfile"), []byte("FROM scratch\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(ws, Dir, "Containerfile"), []byte("FROM scratch\n"), 0o644))
	host := t.TempDir()

	tests := []struct {
		name    string
		config  string
		host    *Mount
		wantErr string
	}{
		{name: "context in a writable mount", config: "mounts:\n  - source: out\n    target: o\n    readonly: false\nbuild:\n  context: ../out/ctx\n", wantErr: `lies in the writable mount source "out"`},
		{name: "containerfile in a writable mount", config: "mounts:\n  - source: out\n    target: o\n    readonly: false\nbuild:\n  containerfile: ../out/Containerfile\n", wantErr: `lies in the writable mount source "out"`},
		{name: "context is the writable mount", config: "mounts:\n  - source: out/ctx\n    target: o\n    readonly: false\nbuild:\n  context: ../out/ctx\n", wantErr: "writable mount source"},
		{name: "read-only mount", config: "mounts:\n  - source: out\n    target: o\nbuild:\n  context: ../out/ctx\n  containerfile: ../out/Containerfile\n"},
		{name: "writable mount inside the context", config: "mounts:\n  - source: out\n    target: o\n    readonly: false\nbuild:\n  context: ..\n"},
		{name: "writable override mount elsewhere", config: "build:\n  context: ../out/ctx\n", host: &Mount{Source: host, Target: "/srv/h", ReadOnly: new(bool), Host: true}},
		{name: "writable override mount of the context", config: "build:\n  context: ../out/ctx\n", host: &Mount{Source: filepath.Join(ws, "out"), Target: "/srv/h", ReadOnly: new(bool), Host: true}, wantErr: "writable mount source"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg, err := Parse([]byte("name: p\n" + tt.config))
			require.NoError(t, err)
			if tt.host != nil {
				cfg.Mounts = append(cfg.Mounts, *tt.host)
			}
			_, contextErr := cfg.ContextPath(ws)
			_, fileErr := cfg.ContainerfilePath(ws)
			err = errors.Join(contextErr, fileErr)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			assert.NoError(t, err)
		})
	}
}
