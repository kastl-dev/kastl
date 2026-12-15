package tui

import (
	"strconv"
	"strings"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/kastl-dev/kastl/internal/termsafe"
)

// Mount fields of the mount dialog.
const (
	mountFieldPath = iota
	mountFieldName
)

// maxMountInput bounds a field of the mount dialog (a host path, PATH_MAX).
const maxMountInput = 4096

// mountPrompt is the open dialog of 'kastl mount': a host directory and an optional name,
// mounted read-only at /mnt/host/<name> in the running VM until it stops.
type mountPrompt struct {
	vm         string
	path, name string
	// field is the field typed into (mountFieldPath or mountFieldName).
	field int
}

// unmountPrompt is the open dialog of 'kastl unmount': which mount of 'kastl mount' to
// remove (names chosen on the host), and whether to detach it although the VM reports it
// in use.
type unmountPrompt struct {
	vm     string
	names  []string
	cursor int
	force  bool
}

// askMount opens the mount dialog for the selected (running) VM.
func (o *Overview) askMount() {
	vm, ok := o.vmFor(ActionMount)
	if !ok || o.busy(vm.Name) {
		return
	}
	o.mount = &mountPrompt{vm: vm.Name}
}

// askUnmount opens the unmount dialog for the selected (running) VM, if it has mounts of
// 'kastl mount'.
func (o *Overview) askUnmount() {
	vm, ok := o.vmFor(ActionUnmount)
	if !ok || o.busy(vm.Name) {
		return
	}
	var names []string
	for _, m := range o.infos[vm.Name].Mounts {
		if m.Runtime {
			names = append(names, m.Name)
		}
	}
	if len(names) == 0 {
		o.setStatus("VM " + vm.Name + " has no mounts of 'kastl mount' – M mounts a host folder")
		return
	}
	o.unmount = &unmountPrompt{vm: vm.Name, names: names}
}

// mountKey handles a key while the mount dialog is open. Text goes into the active field;
// tab switches fields, so the dialog's actions use named keys only.
func (o *Overview) mountKey(msg tea.KeyPressMsg) tea.Cmd {
	field := &o.mount.path
	if o.mount.field == mountFieldName {
		field = &o.mount.name
	}
	switch msg.String() {
	case "esc", "ctrl+c":
		return o.do(actCancel)
	case "enter":
		return o.do(actConfirm)
	case "tab", "shift+tab", "up", "down":
		o.mount.field = 1 - o.mount.field
	case "backspace":
		runes := []rune(*field)
		if len(runes) > 0 {
			*field = string(runes[:len(runes)-1])
		}
	case "ctrl+u":
		*field = ""
	case "ctrl+w":
		// Deletes the last path element, like a shell.
		trimmed := strings.TrimRight(*field, "/")
		*field = trimmed[:strings.LastIndex(trimmed, "/")+1]
	default:
		o.typeMount(msg.Text)
	}
	return nil
}

// typeMount appends typed or pasted text to the active field of the mount dialog, without
// control characters (a pasted newline would otherwise end up in the path).
func (o *Overview) typeMount(text string) {
	if o.mount == nil {
		return
	}
	field := &o.mount.path
	if o.mount.field == mountFieldName {
		field = &o.mount.name
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, text)
	if len(*field)+len(clean) <= maxMountInput {
		*field += clean
	}
}

// confirmMount mounts the directory of the mount dialog, unless the VM stopped, went away
// or got busy meanwhile.
func (o *Overview) confirmMount() tea.Cmd {
	prompt := o.mount
	if strings.TrimSpace(prompt.path) == "" {
		o.setStatus("type the host directory to mount")
		return nil
	}
	o.mount = nil
	vm, ok := o.promptVM(prompt.vm, ActionMount)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	name := strings.TrimSpace(prompt.name)
	cmd, err := o.backend.MountCommand(vm, prompt.path, name)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	title := ActionMount + " " + vm.Name + " " + termsafe.Line(prompt.path)
	if name != "" {
		title += " --name " + termsafe.Line(name)
	}
	return o.runJob(vm.Name, ActionMount, title, cmd, nil)
}

// unmountKey handles a key while the unmount dialog is open.
func (o *Overview) unmountKey(key string) tea.Cmd {
	switch key {
	case "esc", "n", "N", "q", "ctrl+c":
		return o.do(actCancel)
	case "enter", "y", "Y":
		return o.do(actConfirm)
	case "f", "F":
		return o.do(actForceUnmount)
	case "down", "j":
		o.unmount.cursor = min(o.unmount.cursor+1, len(o.unmount.names)-1)
	case "up", "k":
		o.unmount.cursor = max(o.unmount.cursor-1, 0)
	default:
		n, err := strconv.Atoi(key)
		if err == nil && n >= 1 && n <= len(o.unmount.names) {
			o.unmount.cursor = n - 1
		}
	}
	return nil
}

// confirmUnmount removes the chosen mount, unless the VM stopped, went away or got busy
// meanwhile.
func (o *Overview) confirmUnmount() tea.Cmd {
	prompt := o.unmount
	o.unmount = nil
	vm, ok := o.promptVM(prompt.vm, ActionUnmount)
	if !ok || o.busy(vm.Name) {
		return nil
	}
	name := prompt.names[prompt.cursor]
	cmd, err := o.backend.UnmountCommand(vm, name, prompt.force)
	if err != nil {
		o.setStatus(termsafe.Line(err.Error()))
		return nil
	}
	title := ActionUnmount + " " + vm.Name + " " + name
	if prompt.force {
		title += " --force"
	}
	return o.runJob(vm.Name, ActionUnmount, title, cmd, nil)
}

// mountDialog renders the mount dialog and returns it with its buttons and their row.
func (o *Overview) mountDialog() (string, []button, int) {
	prompt := o.mount
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	fieldLine := func(label, value, hint string, active bool) string {
		marker := "  "
		if active {
			marker = accent.Render("▸ ")
			value = accent.Render(termsafe.Line(value) + "█")
		} else {
			value = termsafe.Line(value)
		}
		if hint != "" {
			value += dim.Render("  " + hint)
		}
		return marker + label + value
	}
	name := "/mnt/host/" + prompt.name
	nameHint := ""
	if prompt.name == "" {
		nameHint = "(default: the directory's name)"
	}
	body := []string{
		"Mount a host directory read-only into " + accent.Render(prompt.vm) + " until it stops.",
		"Nothing is stored: a restart or stop removes it. Persistent mounts belong in the config.",
		"",
		fieldLine("Directory  ", prompt.path, "", prompt.field == mountFieldPath),
		fieldLine("Name       ", prompt.name, nameHint, prompt.field == mountFieldName),
		"",
		dim.Render("In the VM: ") + termsafe.Line(name),
		dim.Render("An absolute path or ~/…; never the project, its .git or .kastl, kastl's own"),
		dim.Render("directories or a writable mount of the VM."),
	}
	return dialog("Mount · "+prompt.vm, body,
		[]button{
			{key: "enter", label: "Mount", action: actConfirm},
			{key: "tab", label: "next field", action: actMountField},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// unmountDialog renders the unmount dialog and returns it with its buttons and their row.
func (o *Overview) unmountDialog() (string, []button, int) {
	prompt := o.unmount
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	sources := map[string]string{}
	for _, m := range o.infos[prompt.vm].Mounts {
		if m.Runtime {
			sources[m.Name] = m.Source
		}
	}
	body := []string{"Which mount of 'kastl mount' should be removed from the VM?", ""}
	for i, name := range prompt.names {
		marker := "  "
		target := "/mnt/host/" + name
		if i == prompt.cursor {
			marker, target = accent.Render("▸ "), accent.Render(target)
		}
		number := "  "
		if i < 9 {
			number = strconv.Itoa(i+1) + " "
		}
		body = append(body, marker+dim.Render(number)+target+dim.Render(" ← "+termsafe.Line(sources[name])))
	}
	check := "[ ]"
	if prompt.force {
		check = accent.Render("[x]")
	}
	body = append(body, "",
		check+" detach even if the VM reports it in use (f)",
		dim.Render("The in-use check runs in the VM and is advisory."))
	return dialog("Unmount · "+prompt.vm, body,
		[]button{
			{key: "enter", label: "Unmount", action: actConfirm},
			{key: "f", label: "force", action: actForceUnmount},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// runtimeMountCount counts the mounts of 'kastl mount' in info.
func runtimeMountCount(info VMInfo) int {
	n := 0
	for _, m := range info.Mounts {
		if m.Runtime {
			n++
		}
	}
	return n
}
