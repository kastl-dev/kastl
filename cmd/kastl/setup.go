package main

import (
	"fmt"

	"github.com/desertbit/grumble"

	"github.com/kastl-dev/kastl/internal/sshcfg"
)

// registerSetup adds the setup command.
func registerSetup(app *grumble.App) {
	app.AddCommand(&grumble.Command{
		Name:      "setup",
		Help:      "one-time host setup: include the kastl hosts in ~/.ssh/config",
		HelpGroup: groupSetup,
		Run: func(c *grumble.Context) error {
			changed, err := sshcfg.InstallInclude()
			if err != nil {
				return err
			}
			if changed {
				fmt.Println("Added 'Include config.d/kastl-*.conf' to ~/.ssh/config.")
			} else {
				fmt.Println("~/.ssh/config already includes the kastl hosts.")
			}
			return nil
		},
	})
}
