// Command agent is the init process (PID 1) inside a kastl VM, installed as kastl-agent.
//
// It is built separately from kastl, contains only the guest side and is embedded into
// kastl, which installs it into every VM image at /usr/local/sbin/kastl-agent.
package main

import (
	"github.com/kastl-dev/kastl/internal/agent"
)

func main() {
	agent.Main()
}
