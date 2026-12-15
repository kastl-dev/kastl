package agentclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/kastl-dev/kastl/internal/termsafe"
)

const (
	// mountTimeout bounds the mount request: the agent waits up to 10 s for the share to
	// show up in the guest.
	mountTimeout = 15 * time.Second
	// maxReasonBytes bounds a reason the guest reports.
	maxReasonBytes = 200
)

// ErrMountBusy is returned by UnmountShare if the guest reports the mount in use. The check
// runs in the guest: advisory only.
var ErrMountBusy = errors.New("the VM reports the mount in use")

// Hotplug reports whether the guest can mount shares added while the VM runs, and if not,
// the guest's reason (neutralized for terminals, untrusted).
func (c *Client) Hotplug(ctx context.Context) (bool, string, error) {
	body, err := c.do(ctx, c.requestTimeout, http.MethodGet, "/v1/mounts/hotplug", nil)
	if err != nil {
		return false, "", err
	}
	var resp struct {
		Supported bool   `json:"supported"`
		Reason    string `json:"reason"`
	}
	err = json.Unmarshal(body, &resp)
	if err != nil {
		return false, "", fmt.Errorf("decode agent hot-plug status: %w", err)
	}
	return resp.Supported, shortReason(resp.Reason), nil
}

// MountShare asks the guest to mount the hot-plugged share with the tag at its runtime
// mount directory under name. The guest's answer is untrusted: the host never relies on it.
func (c *Client) MountShare(ctx context.Context, tag, name string) error {
	_, err := c.do(ctx, mountTimeout, http.MethodPost, "/v1/mounts", map[string]string{"tag": tag, "name": name})
	return withReason(err)
}

// UnmountShare asks the guest to unmount the runtime mount name; force detaches it even if
// it is in use. ErrMountBusy if the guest reports it in use.
func (c *Client) UnmountShare(ctx context.Context, name string, force bool) error {
	path := "/v1/mounts/" + url.PathEscape(name)
	if force {
		path += "?force=1"
	}
	_, err := c.do(ctx, c.requestTimeout, http.MethodDelete, path, nil)
	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Code == http.StatusConflict {
		return ErrMountBusy
	}
	return withReason(err)
}

// withReason adds the guest's reason of a failed request to err.
func withReason(err error) error {
	var statusErr *StatusError
	if errors.As(err, &statusErr) && statusErr.Message != "" {
		return fmt.Errorf("%w (the VM says: %s)", err, statusErr.Message)
	}
	return err
}

// shortReason neutralizes and bounds a reason the guest gave.
func shortReason(reason string) string {
	if len(reason) > maxReasonBytes {
		reason = reason[:maxReasonBytes]
	}
	return termsafe.Line(reason)
}
