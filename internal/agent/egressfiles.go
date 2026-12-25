package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kastl-dev/kastl/internal/seed"
)

const (
	// caBeginMarker and caEndMarker enclose the CA of the egress proxy in bundles kastl
	// appends it to (images without update-ca-certificates or update-ca-trust).
	caBeginMarker = "# BEGIN kastl egress proxy CA"
	caEndMarker   = "# END kastl egress proxy CA"
	// claudeCredentialsFile is Claude Code's login, relative to the user's home.
	claudeCredentialsFile = ".claude/.credentials.json"
	// placeholderMarker identifies a credentials file kastl wrote (of Claude Code or Codex).
	placeholderMarker = "kastl-placeholder"
	// claudeLoginKey is the entry of the login in the credentials file.
	claudeLoginKey = "claudeAiOauth"
	// codexCredentialsFile is the credentials file of Codex in the user's home.
	codexCredentialsFile = ".codex/auth.json"
)

// caBundles returns the system CA bundles of common distributions, the first existing one is
// used for SSL_CERT_FILE and REQUESTS_CA_BUNDLE.
func caBundles() []string {
	return []string{
		"/etc/ssl/certs/ca-certificates.crt", // Debian, Ubuntu, Alpine, Arch
		"/etc/pki/tls/certs/ca-bundle.crt",   // Fedora, RHEL
		"/etc/ssl/ca-bundle.pem",             // openSUSE
		"/etc/ssl/cert.pem",                  // Alpine (LibreSSL), others
	}
}

// setupEgressCA installs the CA of the egress proxy (or removes an old one: the root disk
// persists until the next build) and returns the session environment for it plus
// warnings. root is "/" outside tests.
func setupEgressCA(logger *slog.Logger, r *reaper, root, caPEM string) ([]string, []string) {
	var warnings []string
	path := filepath.Join(root, seed.EgressCAPath)
	// Fedora-style trust stores read their anchors from another directory.
	anchors := filepath.Join(root, "/etc/pki/ca-trust/source/anchors")
	anchor := filepath.Join(anchors, "kastl-egress.crt")
	if caPEM == "" {
		removed := false
		for _, old := range []string{path, anchor} {
			// Best effort; a stale CA only matters with its key on the host.
			removed = os.Remove(old) == nil || removed
		}
		if !removed {
			return nil, nil
		}
		removeFromBundles(root)
		refreshTrust(logger, r, root)
		return nil, nil
	}

	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte(caPEM), 0o644) //nolint:gosec // A certificate is public.
	}
	if err != nil {
		return nil, []string{fmt.Sprintf("egress proxy CA: %v", err)}
	}
	_, err = os.Stat(anchors)
	if err == nil {
		err = os.WriteFile(anchor, []byte(caPEM), 0o644) //nolint:gosec // Public.
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("egress proxy CA: %v", err))
		}
	}
	if !refreshTrust(logger, r, root) {
		// No tool: append to the bundles directly.
		removeFromBundles(root)
		for _, bundle := range caBundles() {
			appendToBundle(filepath.Join(root, bundle), caPEM)
		}
	}

	env := []string{"NODE_EXTRA_CA_CERTS=" + seed.EgressCAPath}
	for _, bundle := range caBundles() {
		data, err := os.ReadFile(filepath.Join(root, bundle))
		if err == nil && bytes.Contains(data, []byte(strings.TrimSpace(caPEM))) {
			env = append(env, "SSL_CERT_FILE="+bundle, "REQUESTS_CA_BUNDLE="+bundle)
			break
		}
	}
	if len(env) == 1 {
		warnings = append(warnings, "egress proxy CA: no system CA bundle found, only Node.js programs trust it "+
			"(install ca-certificates in the image)")
	}
	return env, warnings
}

// refreshTrust runs the image's tool that rebuilds the CA bundles and reports whether there
// was one.
func refreshTrust(logger *slog.Logger, r *reaper, root string) bool {
	for _, tool := range [][]string{{"update-ca-certificates"}, {"update-ca-trust", "extract"}} {
		binary := lookPath(tool[0], systemPath)
		if binary == "" || root != "/" {
			continue
		}
		cmd := exec.Command(binary, tool[1:]...)
		cmd.Env = []string{"PATH=" + systemPath}
		cmd.Dir = "/"
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stdout
		status, err := r.start(cmd)
		if err != nil {
			logger.Warn("rebuild CA bundles", "tool", tool[0], "err", err)
			return false
		}
		ws := <-status
		if ws.Signaled() || ws.ExitStatus() != 0 {
			logger.Warn("rebuild CA bundles failed", "tool", tool[0], "exit", ws.ExitStatus())
			return false
		}
		return true
	}
	return false
}

// appendToBundle adds caPEM between markers to an existing bundle.
func appendToBundle(path, caPEM string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return // No such bundle.
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, caBeginMarker+"\n"+strings.TrimSpace(caPEM)+"\n"+caEndMarker+"\n"...)
	_ = os.WriteFile(path, data, 0o644) //nolint:gosec // Best effort; a bundle is public.
}

// removeFromBundles removes what appendToBundle added.
func removeFromBundles(root string) {
	for _, bundle := range caBundles() {
		path := filepath.Join(root, bundle)
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		cleaned, changed := removeMarked(string(data))
		if changed {
			_ = os.WriteFile(path, []byte(cleaned), 0o644) //nolint:gosec // Best effort; public.
		}
	}
}

// removeMarked removes the blocks between the CA markers.
func removeMarked(data string) (string, bool) {
	changed := false
	for {
		start := strings.Index(data, caBeginMarker)
		if start < 0 {
			return data, changed
		}
		end := strings.Index(data[start:], caEndMarker)
		if end < 0 {
			return data, changed
		}
		end = start + end + len(caEndMarker)
		if end < len(data) && data[end] == '\n' {
			end++
		}
		data = data[:start] + data[end:]
		changed = true
	}
}

// claudeOAuth is Claude Code's login in its credentials file (claudeLoginKey).
type claudeOAuth struct {
	AccessToken  string   `json:"accessToken"`
	RefreshToken string   `json:"refreshToken"`
	ExpiresAt    int64    `json:"expiresAt"`
	Scopes       []string `json:"scopes"`
	// SubscriptionType is the plan. Claude Code works without it, but reports none then, and
	// tools on top of it (the Claude agent of editors) take that for logged out.
	SubscriptionType string `json:"subscriptionType,omitempty"`
}

// setupClaudeLogin writes Claude Code's login with the placeholders of the host's login,
// unless the user's file holds a login of its own. Other entries of the file stay, and so
// does the plan while the host does not know it; the rest of the old login goes (its account
// IDs would be wrong after the host switched accounts). It returns warnings. The agent runs
// as root in a home the user controls: every step goes through descriptors and never follows
// a symlink (a ~/.claude pointing to /etc must not get root to write there).
func setupClaudeLogin(user *guestUser, login *seed.ClaudeLogin) []string {
	if login == nil {
		return nil
	}
	return writeLogin(user, "Claude", claudeCredentialsFile, func(existing []byte) ([]byte, error) {
		entries, plan := parseClaudeCredentials(existing)
		if login.PlanKnown {
			plan = login.SubscriptionType
		}
		var err error
		entries[claudeLoginKey], err = json.Marshal(claudeOAuth{
			AccessToken:      login.AccessToken,
			RefreshToken:     login.RefreshToken,
			ExpiresAt:        login.ExpiresAt,
			Scopes:           login.Scopes,
			SubscriptionType: plan,
		})
		if err != nil {
			return nil, err
		}
		return json.Marshal(entries)
	})
}

// writeLogin writes the credentials file path (relative to the home) of tool with the result
// of content, which gets the file's old content (nil without one). A file without
// placeholders is a login of the VM's own and stays, with a warning.
func writeLogin(user *guestUser, tool, path string, content func(existing []byte) ([]byte, error)) []string {
	dir, err := openUserDir(user, filepath.Dir(path))
	if err != nil {
		return []string{fmt.Sprintf("%s login: %v", tool, err)}
	}
	defer func() {
		_ = dir.Close() // Read-only directory descriptor.
	}()
	name := filepath.Base(path)
	existing, err := readAt(dir, name)
	if err == nil && !bytes.Contains(existing, []byte(placeholderMarker)) && len(bytes.TrimSpace(existing)) > 0 {
		return []string{fmt.Sprintf("~/%s holds a %s login of the VM itself: remove it to use the login "+
			"kept on the host (the token then never enters the VM)", path, tool)}
	}
	if err != nil {
		existing = nil // Missing, or not a file to keep anything of (a symlink).
	}
	data, err := content(existing)
	if err != nil {
		return []string{fmt.Sprintf("%s login: %v", tool, err)}
	}
	err = writeUserFileAt(dir, name, data, user)
	if err != nil {
		return []string{fmt.Sprintf("%s login: write ~/%s: %v", tool, path, err)}
	}
	return nil
}

// codexCredentials is Codex's credentials file with a ChatGPT login.
type codexCredentials struct {
	AuthMode string      `json:"auth_mode"`
	APIKey   *string     `json:"OPENAI_API_KEY"` // null: Codex uses the login.
	Tokens   codexTokens `json:"tokens"`
	// LastRefresh keeps Codex from refreshing at once: the access token tells no expiry.
	LastRefresh time.Time `json:"last_refresh"`
}

type codexTokens struct {
	IDToken      string `json:"id_token"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	AccountID    string `json:"account_id,omitempty"`
}

// setupCodexLogin writes Codex's login with the placeholders of the host's login like
// setupClaudeLogin. Nothing of an old file stays: all of it belongs to one account.
func setupCodexLogin(user *guestUser, login *seed.CodexLogin) []string {
	if login == nil {
		return nil
	}
	return writeLogin(user, "Codex", codexCredentialsFile, func([]byte) ([]byte, error) {
		return json.Marshal(codexCredentials{
			AuthMode: "chatgpt",
			Tokens: codexTokens{
				IDToken:      login.IDToken,
				AccessToken:  login.AccessToken,
				RefreshToken: login.RefreshToken,
				AccountID:    login.AccountID,
			},
			LastRefresh: time.Now().UTC(),
		})
	})
}

// parseClaudeCredentials returns the entries of a credentials file and the plan of its
// login. The entries are never nil; a file that cannot be parsed has none.
func parseClaudeCredentials(data []byte) (map[string]json.RawMessage, string) {
	var entries map[string]json.RawMessage
	err := json.Unmarshal(data, &entries)
	if err != nil || entries == nil {
		return map[string]json.RawMessage{}, ""
	}
	var login claudeOAuth
	err = json.Unmarshal(entries[claudeLoginKey], &login)
	if err != nil {
		return entries, ""
	}
	return entries, login.SubscriptionType
}

// openUserDir opens (creating each missing directory 0700) the directory path (relative,
// e.g. ".config/containers") in the user's home, without following symlinks; every
// directory on the way is chowned to the user (also if the image created it as root; the
// descriptor is the directory itself, never a symlink target).
func openUserDir(user *guestUser, path string) (*os.File, error) {
	parent, err := unix.Open(user.Home, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", user.Home, err)
	}
	walked := "~"
	for _, name := range strings.Split(path, "/") {
		walked += "/" + name
		err = unix.Mkdirat(parent, name, 0o700)
		if err != nil && !errors.Is(err, unix.EEXIST) {
			_ = unix.Close(parent) // The mkdir error is the one to report.
			return nil, fmt.Errorf("create %s: %w", walked, err)
		}
		fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		_ = unix.Close(parent) // Read-only directory descriptor, no longer needed.
		if err != nil {
			return nil, fmt.Errorf("open %s (must be a directory, not a symlink): %w", walked, err)
		}
		err = unix.Fchown(fd, user.UID, user.GID)
		if err != nil {
			_ = unix.Close(fd) // The chown error is the one to report.
			return nil, fmt.Errorf("chown %s: %w", walked, err)
		}
		parent = fd
	}
	return os.NewFile(uintptr(parent), filepath.Join(user.Home, path)), nil
}

// readAt reads the regular file name in dir without following a symlink.
func readAt(dir *os.File, name string) ([]byte, error) {
	fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	defer func() {
		_ = file.Close() // Read only.
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	return io.ReadAll(io.LimitReader(file, 1<<20))
}

// writeUserFileAt writes data to name in dir (0600) owned by user, replacing a symlink
// rather than following it.
func writeUserFileAt(dir *os.File, name string, data []byte, user *guestUser) error {
	dirFd := int(dir.Fd())
	tmp := name + ".kastl-tmp"
	_ = unix.Unlinkat(dirFd, tmp, 0) // Leftover of an interrupted write.
	fd, err := unix.Openat(dirFd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), tmp)
	_, err = file.Write(data)
	if err == nil {
		err = file.Chown(user.UID, user.GID)
	}
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = unix.Renameat(dirFd, tmp, dirFd, name)
	}
	if err != nil {
		_ = unix.Unlinkat(dirFd, tmp, 0) // Best effort.
		return err
	}
	return nil
}

// withDefaults returns env plus the entries of defaults (KEY=VALUE) whose key env does not
// set: the user's env wins.
func withDefaults(env, defaults []string) []string {
	out := slices.Clone(env)
	for _, entry := range defaults {
		key, _, _ := strings.Cut(entry, "=")
		set := slices.ContainsFunc(env, func(existing string) bool {
			return strings.HasPrefix(existing, key+"=")
		})
		if !set {
			out = append(out, entry)
		}
	}
	return out
}
