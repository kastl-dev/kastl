package tui

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/kastl-dev/kastl/internal/config"
	"github.com/kastl-dev/kastl/internal/inventory"
	"github.com/kastl-dev/kastl/internal/termsafe"
)

// overviewLayout holds the panel rectangles.
type overviewLayout struct {
	vms, details, output rect
}

// layout computes the panel rectangles.
func (o *Overview) layout() overviewLayout {
	bodyY, bodyH := 1, max(o.height-2, 8)
	leftW := min(max(o.width/3, 30), 50)
	// [2] grows with its content (commits, mounts, warnings) but leaves [3] at least a
	// third of the height; it does not shrink below the former fixed size.
	detailsH := min(max(len(o.detailLines())+2, min(14, bodyH/2)), bodyH-max(bodyH/3, 4))
	return overviewLayout{
		vms:     rect{x: 0, y: bodyY, w: leftW, h: bodyH},
		details: rect{x: leftW, y: bodyY, w: max(o.width-leftW, 20), h: detailsH},
		output:  rect{x: leftW, y: bodyY + detailsH, w: max(o.width-leftW, 20), h: bodyH - detailsH},
	}
}

// outputHeight is the number of visible output lines.
func (o *Overview) outputHeight() int {
	return max(o.layout().output.h-2, 1)
}

// View implements tea.Model.
func (o *Overview) View() tea.View {
	if o.review != nil {
		return o.review.View()
	}
	v := tea.NewView(o.render())
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	if o.mouseReleased {
		v.MouseMode = tea.MouseModeNone
	}
	return v
}

// render returns the frame content.
func (o *Overview) render() string {
	if o.width == 0 {
		return "loading…"
	}
	l := o.layout()

	var body string
	switch {
	case o.help:
		body = lipgloss.Place(o.width, o.height-2, lipgloss.Center, lipgloss.Center,
			drawBox("Keys", true, min(o.width-2, 90), min(o.height-2, len(o.overviewHelp())+2), o.overviewHelp(), o.pal))
	case o.destroy != nil:
		body, _, _ = o.destroyDialog()
	case o.build != nil:
		body, _, _ = o.buildDialog()
	case o.grow != nil:
		body, _, _ = o.growDialog()
	case o.gitPush != nil:
		body, _, _ = o.gitPushDialog()
	case o.confirmQuit:
		body, _, _ = o.quitDialog()
	case o.cancel != nil:
		body, _, _ = o.cancelDialog()
	case o.stop != nil:
		body, _, _ = o.stopDialog()
	case o.follow != nil:
		body, _, _ = o.followDialog()
	case o.restart != nil:
		body, _, _ = o.restartDialog()
	case o.pick != nil:
		body, _, _ = o.pickDialog()
	case o.mount != nil:
		body, _, _ = o.mountDialog()
	case o.unmount != nil:
		body, _, _ = o.unmountDialog()
	case o.confirmPrune:
		body, _, _ = o.pruneDialog()
	default:
		right := lipgloss.JoinVertical(lipgloss.Left, o.viewDetails(l.details), o.viewOutput(l.output))
		body = lipgloss.JoinHorizontal(lipgloss.Top, o.viewVMs(l.vms), right)
	}
	return lipgloss.JoinVertical(lipgloss.Left, o.viewHeader(), body, o.viewFooter())
}

// pruneDialog renders the prune confirmation and returns it with its buttons and their row.
func (o *Overview) pruneDialog() (string, []button, int) {
	// The dry run's output in [3] is hidden by the dialog: show its list here.
	body := []string{"Remove these VMs, images and entries? Data disks of the VMs are deleted.", ""}
	var listed []string
	if out := o.outputs[hostKey]; out != nil {
		// The dry run is the last job of the host output: everything after its title line.
		start := 0
		for i, line := range out.lines {
			if strings.Contains(ansi.Strip(line), "$ kastl "+ActionDryRun) {
				start = i + 1
			}
		}
		for _, line := range out.lines[start:] {
			if strings.TrimSpace(ansi.Strip(line)) != "" && !strings.HasPrefix(ansi.Strip(line), "✓") {
				listed = append(listed, line)
			}
		}
	}
	room := max(o.height-12, 3)
	if len(listed) > room {
		listed = append(listed[:room-1], fmt.Sprintf("… %d more, see [3] after closing this dialog", len(listed)-room+1))
	}
	body = append(body, listed...)
	return dialog("Prune", body,
		[]button{{key: "y", label: "Prune", action: actConfirm}, {key: "n", label: "Cancel", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// destroyDialog renders the destroy confirmation and returns it with its buttons and their row.
func (o *Overview) destroyDialog() (string, []button, int) {
	prompt := o.destroy
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	if prompt.withoutProject {
		body := []string{
			"Deletes the VM including its data disk, images and local override.",
			"The project is not reachable: VM commits cannot be backed up,",
			"commits not fetched before are lost.",
			"",
			"Type the VM name to confirm: " + accent.Render(prompt.typed+"█"),
		}
		return dialog("Destroy "+prompt.vm, body,
			[]button{
				{key: "enter", label: "Destroy", action: actConfirm},
				{key: "esc", label: "Cancel", action: actCancel},
			},
			o.width, o.height-2, 1, o.pal)
	}
	body := []string{
		"Deletes the VM including its data disk and images.",
		"Uncommitted changes and files outside the repository are lost.",
		"VM commits missing on the host are saved under refs/kastl-backup/.",
	}
	info, ok := o.infos[prompt.vm]
	if ok && info.Dirty > 0 {
		body = append(body, lipgloss.NewStyle().Foreground(o.pal.warn).Render(
			fmt.Sprintf("⚠ ✎ %d uncommitted file(s) in the VM repository will be lost", info.Dirty)))
	}
	if ok && info.Incoming > 0 {
		body = append(body, lipgloss.NewStyle().Foreground(o.pal.warn).Render(
			fmt.Sprintf("⚠ ↓%d unmerged VM commit(s) on %s will be backed up", info.Incoming, termsafe.Line(info.Branch))))
	}
	for _, b := range info.OtherBranches {
		body = append(body, lipgloss.NewStyle().Foreground(o.pal.warn).Render(
			fmt.Sprintf("⚠ ↓%d unmerged VM commit(s) on %s will be backed up", b.Commits, termsafe.Line(b.Branch))))
	}
	check := "[ ]"
	confirm := "Destroy"
	if prompt.recreate {
		check, confirm = accent.Render("[x]"), "Destroy & start fresh"
	}
	body = append(body, "",
		check+" start a fresh VM afterwards (tab)",
		"Type the VM name to confirm: "+accent.Render(prompt.typed+"█"),
	)
	return dialog("Destroy "+prompt.vm, body,
		[]button{
			{key: "enter", label: confirm, action: actConfirm},
			{key: "tab", label: "start fresh", action: actRecreate},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// gitPushDialog renders the git push confirmation and returns it with its buttons and
// their row.
func (o *Overview) gitPushDialog() (string, []button, int) {
	info := o.gitPush.info
	branch := termsafe.Line(info.Branch)
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)

	var body []string
	if info.Upstream == "" {
		body = append(body,
			"Push "+accent.Render(branch)+" to "+accent.Render(termsafe.Line(info.PushRemote))+
				" and set it as upstream:",
			accent.Render("git push --set-upstream "+termsafe.Line(info.PushRemote)+" "+branch))
	} else {
		body = append(body,
			"Push "+accent.Render(branch)+" to "+accent.Render(termsafe.Line(info.Upstream))+":",
			accent.Render("git push "+termsafe.Line(info.PushRemote)+" "+branch))
	}
	if info.Unpushed > 0 {
		body = append(body, fmt.Sprintf("%d commit(s) not pushed yet.", info.Unpushed))
	}
	if info.Behind > 0 {
		body = append(body, lipgloss.NewStyle().Foreground(o.pal.warn).Render(fmt.Sprintf(
			"⚠ %s has %d commit(s) not in %s: the push may be rejected, pull first",
			termsafe.Line(info.Upstream), info.Behind, branch)))
	}
	body = append(body, lipgloss.NewStyle().Foreground(o.pal.dim).Render(
		"Runs on this terminal: ssh and git can ask for a passphrase, password or host key."))
	return dialog("git push · "+o.gitPush.vm, body,
		[]button{{key: "y", label: "Push", action: actConfirm}, {key: "n", label: "Cancel", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// cancelDialog renders the confirmation to cancel a running job and returns it with its
// buttons and their row.
func (o *Overview) cancelDialog() (string, []button, int) {
	j := o.cancel.job
	body := []string{
		"Interrupt " + lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true).Render(j.name) + " like Ctrl-C in a terminal?",
		fmt.Sprintf("Processes still running after %s are killed.", killDelay(j.action)),
	}
	if j.action == ActionStart {
		body = append(body, lipgloss.NewStyle().Foreground(o.pal.dim).Render(
			"A VM that already booted keeps running; T (finish start) completes its setup."))
	}
	return dialog("Cancel · "+o.cancel.key, body,
		[]button{{key: "y", label: "Cancel " + j.action, action: actConfirm}, {key: "n", label: "Keep running", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// stopDialog renders the stop confirmation and returns it with its buttons and their row.
func (o *Overview) stopDialog() (string, []button, int) {
	body := []string{
		"Stop " + lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true).Render(o.stop.vm) + "?",
		"Shells and every other process in the VM end.",
	}
	body = append(body, o.syncNotes(o.infos[o.stop.vm])...)
	return dialog("Stop · "+o.stop.vm, body,
		[]button{{key: "y", label: "Stop", action: actConfirm}, {key: "n", label: "Keep running", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// followDialog renders the question after merging another VM branch into the current host
// branch and returns it with its buttons and their row.
func (o *Overview) followDialog() (string, []button, int) {
	prompt := o.follow
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	branch, into := termsafe.Line(prompt.branch), termsafe.Line(prompt.into) // The VM names its branch.
	body := []string{
		"Merged " + accent.Render(termsafe.Line("vm/"+prompt.branch)) + " into " + accent.Render(into) + ".",
		"If the VM goes on working on " + accent.Render(branch) + ", its next commits land on a branch the host",
		"does not have again. Push " + accent.Render(into) + " into the VM and switch the VM to it?",
		lipgloss.NewStyle().Foreground(o.pal.dim).Render(
			"Only if the VM has no uncommitted changes and nothing but merged commits on its branch."),
		lipgloss.NewStyle().Foreground(o.pal.dim).Render(
			branch + " stays in the VM; later: kastl push --switch"),
	}
	return dialog("VM branch · "+prompt.vm, body,
		[]button{{key: "y", label: "Push and switch", action: actConfirm}, {key: "n", label: "Not now", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// pickDialog renders the choice of the VM branch to review and returns it with its buttons
// and their row.
func (o *Overview) pickDialog() (string, []button, int) {
	prompt := o.pick
	info := o.infos[prompt.vm]
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	current := termsafe.Line(info.Branch)
	body := []string{"Which VM branch should " + accent.Render(current) + " be fast-forwarded to?", ""}
	for i, branch := range prompt.branches {
		count := info.Incoming
		for _, b := range info.OtherBranches {
			if b.Branch == branch {
				count = b.Commits
			}
		}
		marker := "  "
		if i == prompt.cursor {
			marker = accent.Render("▸ ")
		}
		number := "  "
		if i < 9 {
			number = strconv.Itoa(i+1) + " "
		}
		// Branch names come from the VM.
		line := marker + dim.Render(number) + "vm/" + termsafe.Line(branch) + dim.Render(fmt.Sprintf("  ↓%d", count))
		if i == prompt.cursor {
			line = marker + dim.Render(number) + accent.Render("vm/"+termsafe.Line(branch)) + dim.Render(fmt.Sprintf("  ↓%d", count))
		}
		body = append(body, line)
	}
	body = append(body, "", dim.Render("The review opens after a fetch; nothing is merged without confirmation."))
	return dialog("Review · "+prompt.vm, body,
		[]button{{key: "enter", label: "Review", action: actConfirm}, {key: "esc", label: "Cancel", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}

// restartDialog renders the restart dialog and returns it with its buttons and their row.
func (o *Overview) restartDialog() (string, []button, int) {
	prompt := o.restart
	check := "[ ]"
	if prompt.rebuild {
		check = lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true).Render("[x]")
	}
	body := []string{
		"Restart " + lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true).Render(prompt.vm) + "?",
		"Shells and every other process in the VM end.",
	}
	body = append(body, o.syncNotes(o.infos[prompt.vm])...)
	body = append(body, "",
		check+" rebuild the root disk from the Containerfile first",
		lipgloss.NewStyle().Foreground(o.pal.dim).Render("The VM keeps running during the build; the data disk is kept."))
	return dialog("Restart · "+prompt.vm, body,
		[]button{
			{key: "enter", label: "Restart", action: actConfirm},
			{key: "b", label: "rebuild", action: actRebuild},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// buildDialog renders the build dialog and returns it with its buttons and their row.
func (o *Overview) buildDialog() (string, []button, int) {
	prompt := o.build
	check := func(on bool) string {
		if on {
			return lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true).Render("[x]")
		}
		return "[ ]"
	}
	return dialog("Build "+prompt.vm,
		[]string{
			"Rebuilds the root disk from the Containerfile.",
			"The data disk with home and repository is kept.",
			"",
			check(prompt.opts.NoCache) + " build without cache",
			check(prompt.opts.Pull) + " pull the base image first",
		},
		[]button{
			{key: "enter", label: "Build", action: actConfirm},
			{key: "c", label: "no cache", action: actNoCache},
			{key: "u", label: "pull", action: actPull},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// growDialog renders the data disk question before a start or restart and returns it with
// its buttons and their row.
func (o *Overview) growDialog() (string, []button, int) {
	prompt := o.grow
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	verb := "Start"
	if prompt.action == ActionRestart {
		verb = "Restart"
	}
	return dialog("Data disk · "+prompt.vm,
		[]string{
			"vm.dataDisk of .kastl/config.yaml asks for " + accent.Render(humanSize(prompt.to)) +
				", the data disk has " + humanSize(prompt.from) + ".",
			"The VM can then fill that much host disk space; data disks never shrink.",
			lipgloss.NewStyle().Foreground(o.pal.dim).Render(
				"The value may come from a commit of the VM; vm.dataDisk of the local override grows it without asking."),
		},
		[]button{
			{key: "y", label: verb + " and grow", action: actConfirm},
			{key: "n", label: verb + " without", action: actKeepSize},
			{key: "esc", label: "Cancel", action: actCancel},
		},
		o.width, o.height-2, 1, o.pal)
}

// viewHeader renders the title and the status or job line.
func (o *Overview) viewHeader() string {
	title := " " + brandMark(o.pal)
	if o.version != "" {
		title += lipgloss.NewStyle().Foreground(o.pal.dim).Render(" " + o.version)
	}
	count := ""
	if o.inv != nil {
		running := 0
		for _, vm := range o.inv.VMs {
			if vm.Running() {
				running++
			}
		}
		count = lipgloss.NewStyle().Foreground(o.pal.dim).Render(fmt.Sprintf("  %d VM(s), %d running", len(o.inv.VMs), running))
	}

	var state string
	switch {
	case o.status != "":
		state = lipgloss.NewStyle().Foreground(o.pal.warn).Render(o.status)
	case len(o.jobs) > 0:
		names := make([]string, 0, len(o.jobs))
		for _, j := range o.jobs {
			names = append(names, j.name)
		}
		slices.Sort(names)
		state = lipgloss.NewStyle().Foreground(o.pal.busy).Render("⟳ " + strings.Join(names, ", ") + " …")
	case o.scanErr != nil:
		state = lipgloss.NewStyle().Foreground(o.pal.warn).Render("scan: " + termsafe.Line(o.scanErr.Error()))
	}
	left := title + count
	pad := max(o.width-lipgloss.Width(left)-lipgloss.Width(state)-1, 1)
	return ansi.Truncate(left+strings.Repeat(" ", pad)+state, o.width, "…")
}

// viewVMs renders panel [1].
func (o *Overview) viewVMs(r rect) string {
	width := r.w - 2
	var items []string
	if o.inv != nil {
		for _, vm := range o.inv.VMs {
			items = append(items, o.vmItem(vm, width))
		}
	}
	height := r.h - 2
	offset := listWindow(o.vm, o.vmOff, len(items), height)
	lines := renderList(items, o.vm, offset, height, width, o.focus == paneVMs, o.pal)
	if len(items) == 0 {
		hint := lipgloss.NewStyle().Foreground(o.pal.dim).Render(" no VMs – run 'kastl start' in a project")
		lines = []string{hint}
		if logo := brandLogo(o.pal, width-2); height >= len(logo)+4 {
			lines = []string{""}
			for _, line := range logo {
				lines = append(lines, "  "+line)
			}
			dim := lipgloss.NewStyle().Foreground(o.pal.dim)
			lines = append(lines, "", dim.Render("  no VMs yet –"), dim.Render("  run 'kastl start' in a project"))
		}
	}
	return drawBox("[1] VMs", o.focus == paneVMs, r.w, r.h, lines, o.pal)
}

// vmItem renders a VM list entry: state dot and name on the left; a running job, the
// orphaned mark or the git and warning badges right-aligned.
func (o *Overview) vmItem(vm inventory.VM, width int) string {
	dot := lipgloss.NewStyle().Foreground(o.pal.dim).Render("○")
	if vm.Running() {
		dot = lipgloss.NewStyle().Foreground(o.pal.ok).Render("●")
	}
	left := " " + dot + " " + vm.Name

	var right string
	switch {
	case o.jobs[vm.Name] != nil:
		right = lipgloss.NewStyle().Foreground(o.pal.busy).Render("⟳ " + progressLabel(o.jobs[vm.Name].action))
	case vm.State == inventory.StateOrphaned:
		right = lipgloss.NewStyle().Foreground(o.pal.warn).Render("orphaned")
	default:
		right = o.vmBadges(vm)
	}
	if right == "" {
		return left
	}
	pad := max(width-lipgloss.Width(left)-lipgloss.Width(right)-1, 1)
	return left + strings.Repeat(" ", pad) + right
}

// vmBadges returns the override, git and warning badges of a VM, e.g. "⚙ ↓3 ↑1 ⚠".
func (o *Overview) vmBadges(vm inventory.VM) string {
	var badges []string
	switch {
	case vm.OverrideErr != nil:
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.warn).Render("⚙!"))
	case len(vm.Override) > 0:
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.dim).Render("⚙"))
	}
	if len(vm.Resources.GPUs) > 0 || vm.Resources.GPUNeeded {
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.dim).Render("GPU"))
	}
	if vm.Running() && len(vm.Resources.PendingChanges()) > 0 {
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.accent).Render("↻"))
	}
	info, ok := o.infos[vm.Name]
	if !ok {
		return strings.Join(badges, " ")
	}
	// Any git work left to sync is red, so it is not overlooked.
	alert := lipgloss.NewStyle().Foreground(o.pal.alert).Bold(true)
	if info.Dirty > 0 {
		badges = append(badges, alert.Render("✎"))
	}
	if info.HostDirty > 0 {
		badges = append(badges, alert.Render("✎h"))
	}
	if len(info.Unfetched) > 0 {
		badges = append(badges, alert.Render("↓?"))
	}
	if info.Incoming > 0 {
		badges = append(badges, alert.Render("↓"+strconv.Itoa(info.Incoming)))
	}
	if len(info.OtherBranches) > 0 {
		// VM commits on a branch the host has not checked out (details in [2]).
		badges = append(badges, alert.Render("↓br"))
	}
	switch {
	case info.NotInVM:
		badges = append(badges, alert.Render("↑new"))
	case info.Outgoing > 0:
		badges = append(badges, alert.Render("↑"+strconv.Itoa(info.Outgoing)))
	}
	if len(info.TagsNotInVM) > 0 {
		badges = append(badges, alert.Render("↑tag"))
	}
	switch {
	case info.needsGitPush() && info.Upstream == "":
		badges = append(badges, alert.Render("⇡new"))
	case info.needsGitPush():
		badges = append(badges, alert.Render("⇡"+strconv.Itoa(info.Unpushed)))
	}
	if info.BackupsUnique > 0 {
		// Saved VM commits are safe, only easy to forget: a hint, not an alert.
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.accent).Render("⟲"+strconv.Itoa(info.BackupsUnique)))
	}
	if len(info.Warnings) > 0 {
		badges = append(badges, lipgloss.NewStyle().Foreground(o.pal.warn).Render("⚠"))
	}
	return strings.Join(badges, " ")
}

// viewDetails renders panel [2].
func (o *Overview) viewDetails(r rect) string {
	vm, ok := o.selected()
	if !ok {
		return drawBox("[2] Details", o.focus == paneDetails, r.w, r.h, nil, o.pal)
	}
	return drawBox("[2] "+vm.Name, o.focus == paneDetails, r.w, r.h, o.detailLines(), o.pal)
}

// detailLines returns the content of panel [2] for the selected VM.
func (o *Overview) detailLines() []string {
	vm, ok := o.selected()
	if !ok {
		return nil
	}
	info, ok := o.infos[vm.Name]
	if !ok {
		info = UnknownVMInfo()
	}

	label := lipgloss.NewStyle().Foreground(o.pal.dim)
	status := "stopped"
	if vm.Running() {
		status = lipgloss.NewStyle().Foreground(o.pal.ok).Render(fmt.Sprintf("running (pid %d)", vm.PID))
		if !info.Since.IsZero() {
			status += label.Render(" · up " + humanDuration(o.now().Sub(info.Since)))
		}
	}
	j := o.jobs[vm.Name]
	switch {
	case j != nil && j.cancelled:
		status += lipgloss.NewStyle().Foreground(o.pal.warn).Render(" · ⟳ cancelling " + j.action + "…")
	case j != nil:
		status += lipgloss.NewStyle().Foreground(o.pal.busy).Render(" · ⟳ " + progressLabel(j.action))
	case vm.Running() && vm.SetupPending:
		status += lipgloss.NewStyle().Foreground(o.pal.warn).Render(" · ⚠ start did not finish – T completes it")
	case vm.StrayVMMPID != 0:
		status += lipgloss.NewStyle().Foreground(o.pal.warn).Render(
			fmt.Sprintf(" · ⚠ daemon died, cloud-hypervisor (pid %d) still runs – kill it before starting", vm.StrayVMMPID))
	case vm.Crashed:
		status += lipgloss.NewStyle().Foreground(o.pal.warn).Render(" · ⚠ daemon died – daemon log: l in [3]")
	}
	project := string(vm.State)
	if vm.Reason != "" {
		project += " – " + vm.Reason
	}
	var imageSize int64
	for _, img := range vm.Images {
		imageSize = max(imageSize, img.Size)
	}

	lines := []string{
		label.Render(" Status    ") + status,
		label.Render(" CPU       ") + o.cpuLine(vm),
		label.Render(" RAM       ") + ramLine(vm.Resources),
		label.Render(" Disk      ") + humanSize(vm.DiskBytes) + label.Render(" · image ") + humanSize(imageSize),
		label.Render(" Project   ") + termsafe.Line(project),
		label.Render(" Workspace ") + termsafe.Line(orDash(vm.Workspace)),
		label.Render(" Git       ") + o.gitLine(info),
	}
	lines = slices.Insert(lines, 3, o.gpuLines(vm, info)...) // Below RAM.
	lines = append(lines, o.newCommitLines(info)...)
	lines = append(lines, o.otherBranchLines(info)...)
	lines = append(lines,
		label.Render(" Upstream  ")+o.upstreamLine(info),
		label.Render(" SSH       ")+sshLine(vm, info),
	)
	if len(info.Forwards) > 0 {
		line := "127.0.0.1:" + config.FormatPorts(info.Forwards)
		if !vm.Running() {
			line += label.Render(" · on start")
		}
		lines = append(lines, label.Render(" Forwards  ")+line)
	}
	lines = append(lines, o.mountLines(info)...)
	if info.Backups > 0 {
		lines = append(lines, label.Render(" Backups   ")+o.backupsLine(info))
	}
	lines = append(lines, o.overrideLines(vm)...)
	pending := vm.Resources.PendingChanges()
	if vm.Running() && len(pending) > 0 {
		lines = append(lines, label.Render(" Pending   ")+
			lipgloss.NewStyle().Foreground(o.pal.accent).Render(strings.Join(pending, " · ")+" · restart (R) to apply"))
	}
	warn := lipgloss.NewStyle().Foreground(o.pal.warn)
	for _, w := range info.Warnings {
		lines = append(lines, warn.Render(" ⚠ "+termsafe.Line(w))) // From the untrusted guest, or the daemon quoting config paths.
	}
	return lines
}

// gpuLines show the GPUs of the VM, or that kastl start picks one.
func (o *Overview) gpuLines(vm inventory.VM, info VMInfo) []string {
	label := lipgloss.NewStyle().Foreground(o.pal.dim)
	gpus := info.GPUs
	if len(gpus) == 0 {
		gpus = vm.Resources.GPUs
	}
	automatic := vm.Resources.GPUAutomatic()
	if len(gpus) == 0 {
		if !automatic {
			return nil
		}
		return []string{label.Render(" GPU       ") + "automatic" +
			label.Render(" · a free GPU ready for passthrough on start · pin one with vm.gpus (c)")}
	}
	lines := make([]string, 0, len(gpus))
	for i, g := range gpus {
		prefix := " GPU       "
		if i > 0 {
			prefix = "           "
		}
		line := label.Render(prefix) + termsafe.Line(g)
		switch {
		case !vm.Running():
			line += label.Render(" · on start")
		case automatic:
			line += label.Render(" · picked automatically")
		}
		lines = append(lines, line)
	}
	return lines
}

// newCommitLines lists the newest fetched VM commits to review below the Git line.
func (o *Overview) newCommitLines(info VMInfo) []string {
	if len(info.NewCommits) == 0 {
		return nil
	}
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	lines := make([]string, 0, len(info.NewCommits)+1)
	for _, commit := range info.NewCommits {
		// "<hash> <subject>" from git log --oneline; the subject comes from the VM.
		hash, subject, _ := strings.Cut(commit, " ")
		lines = append(lines, "           "+dim.Render("↓ "+termsafe.Line(hash))+" "+termsafe.Line(subject))
	}
	if more := info.Incoming - len(info.NewCommits); more > 0 {
		lines = append(lines, "           "+dim.Render(fmt.Sprintf("… %d more, review with m", more)))
	}
	return lines
}

// mountLines lists the configured mounts, one per line.
func (o *Overview) mountLines(info VMInfo) []string {
	label := lipgloss.NewStyle().Foreground(o.pal.dim)
	lines := make([]string, 0, len(info.Mounts))
	for i, m := range info.Mounts {
		prefix := " Mounts    "
		if i > 0 {
			prefix = "           "
		}
		mode := label.Render(" (ro)")
		switch {
		case m.Runtime:
			mode = label.Render(" (ro, kastl mount: until the VM stops)")
		case !m.ReadOnly:
			mode = lipgloss.NewStyle().Foreground(o.pal.warn).Render(" (rw)")
		}
		// Paths from the untrusted repository config.
		lines = append(lines, label.Render(prefix)+termsafe.Line(m.Source)+label.Render(" → ")+termsafe.Line(m.Target)+mode)
	}
	return lines
}

// overrideLines describe the local override of a VM, if it has one.
func (o *Overview) overrideLines(vm inventory.VM) []string {
	label := lipgloss.NewStyle().Foreground(o.pal.dim)
	var first string
	switch {
	case vm.OverrideErr != nil:
		first = lipgloss.NewStyle().Foreground(o.pal.warn).Render("INVALID – fix with 'kastl config edit'")
	case len(vm.Override) > 0:
		first = lipgloss.NewStyle().Foreground(o.pal.accent).Render(strings.Join(vm.Override, " · "))
	default:
		return nil
	}
	return []string{
		label.Render(" Override  ") + first,
		label.Render("           " + tildePath(vm.OverridePath)),
	}
}

// tildePath shortens a path below the home directory to ~/…, for display.
func tildePath(path string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	rel, ok := strings.CutPrefix(path, home+string(os.PathSeparator))
	if !ok {
		return path
	}
	return "~/" + rel
}

// gitLine formats the branch, the work left in the VM (uncommitted, not fetched), the
// uncommitted host changes and the commits to review and to push.
func (o *Overview) gitLine(info VMInfo) string {
	if info.Branch == "" {
		return "-"
	}
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	// Any git work left to sync is red, so it is not overlooked.
	alert := lipgloss.NewStyle().Foreground(o.pal.alert).Bold(true)
	line := termsafe.Line(info.Branch)
	if info.Dirty > 0 {
		line += alert.Render(fmt.Sprintf(" · ✎ %d uncommitted in VM", info.Dirty))
	}
	if info.HostDirty > 0 {
		// p and P push commits only; uncommitted host changes would silently stay behind.
		line += alert.Render(fmt.Sprintf(" · ✎h %d uncommitted on host, commit before p", info.HostDirty))
	}
	if len(info.Unfetched) > 0 {
		line += alert.Render(" · ↓? not fetched: " + branchList(info.Unfetched) + " (f)")
	}
	if len(info.TagsNotInVM) > 0 {
		line += alert.Render(" · ↑ tag(s) not in VM: " + branchList(info.TagsNotInVM) + " (p)")
	}
	if len(info.TagsDiffer) > 0 {
		// A push never replaces a VM tag: only deleting it in the VM resolves this.
		line += lipgloss.NewStyle().Foreground(o.pal.warn).Render(
			" · ⚠ tag(s) differ in VM: " + branchList(info.TagsDiffer) + " (git tag -d there, then p)")
	}
	if info.NotInVM {
		// The branch only exists on the host; the commit counts against a stale vm/*
		// branch (if any) would be misleading.
		return line + alert.Render(" · ↑ branch not in VM, push (p)")
	}
	switch {
	case info.Incoming < 0 && len(info.Unfetched) == 0 && len(info.OtherBranches) == 0:
		return line + dim.Render(" · not fetched yet")
	case info.Incoming <= 0 && info.Outgoing <= 0:
		// Other VM branches are listed below the line (otherBranchLines).
		if info.Dirty <= 0 && info.HostDirty <= 0 && len(info.Unfetched) == 0 &&
			len(info.TagsNotInVM) == 0 && len(info.TagsDiffer) == 0 && len(info.OtherBranches) == 0 {
			line += dim.Render(" · in sync")
		}
		return line
	}
	if info.Incoming > 0 {
		line += alert.Render(fmt.Sprintf(" · ↓%d to review (m)", info.Incoming))
	}
	if info.Outgoing > 0 {
		line += alert.Render(fmt.Sprintf(" · ↑%d to push (p)", info.Outgoing))
	}
	return line
}

// backupsLine describes the saved VM states of the project, e.g.
// "3 · 2 with commits on no branch · kastl backups".
func (o *Overview) backupsLine(info VMInfo) string {
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	line := strconv.Itoa(info.Backups)
	switch {
	case info.BackupsUnique > 0:
		line += lipgloss.NewStyle().Foreground(o.pal.accent).Render(
			fmt.Sprintf(" · ⟲ %d with commits on no branch", info.BackupsUnique))
	default:
		line += dim.Render(" · all on a branch, redundant")
	}
	return line + dim.Render(" · kastl backups")
}

// upstreamLine formats the push state of the host branch towards its upstream (git push).
func (o *Overview) upstreamLine(info VMInfo) string {
	if info.Branch == "" || info.PushRemote == "" {
		return "-"
	}
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	// Commits not pushed are red like all git work left, so they are not overlooked.
	alert := lipgloss.NewStyle().Foreground(o.pal.alert).Bold(true)

	var line string
	switch {
	case info.Upstream == "" && info.Unpushed > 0:
		return termsafe.Line(info.PushRemote) + alert.Render(" · ⇡ branch not pushed yet, git push (P)")
	case info.Upstream == "":
		return termsafe.Line(info.PushRemote) + dim.Render(" · no upstream, nothing to push")
	case info.Unpushed > 0:
		line = termsafe.Line(info.Upstream) + alert.Render(fmt.Sprintf(" · ⇡%d not pushed, git push (P)", info.Unpushed))
	case info.Unpushed == 0:
		line = termsafe.Line(info.Upstream) + dim.Render(" · pushed")
	default:
		line = termsafe.Line(info.Upstream)
	}
	if info.Behind > 0 {
		line += lipgloss.NewStyle().Foreground(o.pal.warn).Render(fmt.Sprintf(" · %d behind", info.Behind))
	}
	return line
}

// maxListedBranches is the number of branch names shown before the rest is summarized.
const maxListedBranches = 3

// branchList formats untrusted branch names for one line, e.g. "main, fix +2".
func branchList(branches []string) string {
	shown := make([]string, 0, maxListedBranches)
	for _, branch := range branches[:min(len(branches), maxListedBranches)] {
		shown = append(shown, termsafe.Line(branch))
	}
	list := strings.Join(shown, ", ")
	if len(branches) > maxListedBranches {
		list += fmt.Sprintf(" +%d", len(branches)-maxListedBranches)
	}
	return list
}

// otherBranchAction tells how to merge the VM-only commits of the other VM branch b: m
// if it is the branch m reviews (see VMInfo.ReviewBranch), otherwise on the host.
func otherBranchAction(info VMInfo, b BranchCommits) string {
	name := termsafe.Line(b.Branch) // From the VM.
	switch {
	case b.OnHost:
		return "git switch " + name + ", then m"
	case b.Diverged:
		current := termsafe.Line(info.Branch)
		return "diverged from " + current + ": rebase it onto host/" + current + " in the VM (p puts it there), then m"
	case slices.Contains(info.MergeCandidates(), b.Branch):
		return "m merges it into " + termsafe.Line(info.Branch)
	default:
		return "kastl merge " + name
	}
}

// otherBranchLines lists the other VM branches with commits only in the VM below the Git
// line, with how to merge each.
func (o *Overview) otherBranchLines(info VMInfo) []string {
	if len(info.OtherBranches) == 0 {
		return nil
	}
	dim := lipgloss.NewStyle().Foreground(o.pal.dim)
	alert := lipgloss.NewStyle().Foreground(o.pal.alert).Bold(true)
	lines := make([]string, 0, maxListedBranches+1)
	for i, b := range info.OtherBranches {
		if i == maxListedBranches {
			lines = append(lines, "           "+dim.Render(fmt.Sprintf("… %d more VM branch(es), see kastl fetch",
				len(info.OtherBranches)-i)))
			break
		}
		lines = append(lines, "           "+alert.Render(fmt.Sprintf("↓%d on VM branch %s", b.Commits, termsafe.Line(b.Branch)))+
			dim.Render(" · "+otherBranchAction(info, b)))
	}
	if info.OtherBranchesUnchecked > 0 && len(info.OtherBranches) <= maxListedBranches {
		lines = append(lines, "           "+dim.Render(fmt.Sprintf("%d more VM branch(es) not checked, see kastl fetch",
			info.OtherBranchesUnchecked)))
	}
	return lines
}

// syncNotes returns reminders of work left in the VM: uncommitted changes, commits not
// fetched and fetched commits not merged.
func (o *Overview) syncNotes(info VMInfo) []string {
	warn := lipgloss.NewStyle().Foreground(o.pal.warn)
	var notes []string
	if info.Dirty > 0 {
		notes = append(notes, warn.Render(fmt.Sprintf("⚠ ✎ %d uncommitted file(s) in the VM repository", info.Dirty)))
	}
	if len(info.Unfetched) > 0 {
		notes = append(notes, warn.Render("⚠ ↓? VM commits not fetched yet on "+branchList(info.Unfetched)+" (f fetch)"))
	}
	if info.Incoming > 0 {
		notes = append(notes, warn.Render(fmt.Sprintf("⚠ ↓%d fetched VM commit(s) on %s not merged yet (m review & merge)",
			info.Incoming, termsafe.Line(info.Branch))))
	}
	for _, b := range info.OtherBranches {
		notes = append(notes, warn.Render(fmt.Sprintf("⚠ ↓%d fetched VM commit(s) on %s not merged yet (%s)",
			b.Commits, termsafe.Line(b.Branch), otherBranchAction(info, b))))
	}
	return notes
}

// sshLine formats the SSH endpoint of a VM.
func sshLine(vm inventory.VM, info VMInfo) string {
	line := "kastl shell " + vm.Name
	if info.SSHPort != 0 {
		line = fmt.Sprintf("127.0.0.1:%d · %s", info.SSHPort, line)
	}
	return line
}

// cpuLine formats the vCPU count and the current usage of a running VM.
func (o *Overview) cpuLine(vm inventory.VM) string {
	if vm.Resources.CPUs == 0 {
		return "-"
	}
	line := fmt.Sprintf("%d vCPU", vm.Resources.CPUs)
	if pct, ok := o.cpu[vm.Name]; ok && pct >= 0 && vm.Running() {
		line += fmt.Sprintf(" · %s %.0f%%", usageBar(pct, 10), pct)
	}
	return line
}

// ramLine formats the configured memory and the host memory used by the VMM.
func ramLine(res inventory.Resources) string {
	if res.MemoryBytes == 0 {
		return "-"
	}
	line := humanSize(res.MemoryBytes)
	if res.RSSBytes > 0 {
		pct := float64(res.RSSBytes) / float64(res.MemoryBytes) * 100
		line += fmt.Sprintf(" · %s %s used", usageBar(pct, 10), humanSize(res.RSSBytes))
	}
	return line
}

// usageBar renders a small bar for a percentage, e.g. "▕███░░░░░░░▏".
func usageBar(pct float64, width int) string {
	filled := int(min(max(pct, 0), 100) / 100 * float64(width))
	return "▕" + strings.Repeat("█", filled) + strings.Repeat("░", width-filled) + "▏"
}

// viewOutput renders panel [3].
func (o *Overview) viewOutput(r rect) string {
	titles := map[outputMode]string{
		outputJob: "[3] Output", outputDaemonLog: "[3] Daemon log", outputConsoleLog: "[3] Console log",
		outputPrevDaemonLog: "[3] Daemon log (previous boot)", outputPrevConsoleLog: "[3] Console log (previous boot)",
	}
	title := titles[o.mode]
	switch key := o.outputKey(); {
	case o.mode == outputJob && key == hostKey:
		title += " · host"
	case key != hostKey:
		title += " · " + key
	}

	lines, off := o.visibleOutput()
	end := min(off+o.outputHeight(), len(lines))
	// Build a new slice: indenting in place would modify the stored output on every render.
	var visible []string
	for i := off; i < end; i++ {
		visible = append(visible, " "+lines[i])
	}
	return drawBox(title+"  (l: switch)", o.focus == paneOutput, r.w, r.h, visible, o.pal)
}

// viewFooter renders the clickable key bar.
func (o *Overview) viewFooter() string {
	line, _ := renderButtons(o.footerKeys(), 1, o.pal)
	return ansi.Truncate(" "+line, o.width, "…")
}

// footerButtons returns the footer buttons with their screen positions (for clicks).
func (o *Overview) footerButtons() []button {
	_, buttons := renderButtons(o.footerKeys(), 1, o.pal)
	return buttons
}

// footerKeys returns the key hints of the footer: the actions available for the selected
// VM (while one of its jobs runs only cancelling it, if possible), followed by the global keys.
func (o *Overview) footerKeys() []button {
	var keys []button
	if _, j, ok := o.cancelableJob(); ok {
		keys = append(keys, button{key: "a", label: "cancel " + j.action, action: actCancelJob})
	}
	if vm, ok := o.selected(); ok && o.jobs[vm.Name] == nil {
		for _, action := range o.vmActions(vm) {
			// git push is offered only while there is something to push (the key always works).
			if action == ActionGitPush && !o.infos[vm.Name].needsGitPush() {
				continue
			}
			// Likewise unmount only while there is a mount of 'kastl mount'.
			if action == ActionUnmount && runtimeMountCount(o.infos[vm.Name]) == 0 {
				continue
			}
			keys = append(keys, actionButton(action, vm))
		}
	}
	return append(keys,
		button{key: "l", label: "logs", action: actLogs},
		button{key: "x", label: "prune", action: actPrune},
		o.mouseButton(),
		button{key: "?", label: "help", action: actHelp},
		button{key: "q", label: "quit", action: actQuit},
	)
}

// mouseButton returns the key hint that releases the mouse or takes it back.
func (o *Overview) mouseButton() button {
	if o.mouseReleased {
		return button{key: "!", label: "mouse back", action: actMouse}
	}
	return button{key: "!", label: "select text", action: actMouse}
}

// actionButton returns the key hint of a VM action.
func actionButton(action string, vm inventory.VM) button {
	switch action {
	case ActionStart:
		if vm.Running() {
			return button{key: "T", label: "finish start", action: action}
		}
		return button{key: "S", label: "start", action: action}
	case ActionStop:
		return button{key: "S", label: "stop", action: action}
	case ActionRestart:
		return button{key: "R", label: "restart", action: action}
	case ActionDestroy:
		return button{key: "D", label: "destroy", action: action}
	case ActionBuild:
		return button{key: "b", label: "build", action: action}
	case ActionShell:
		return button{key: "s", label: "shell", action: action}
	case ActionConfig:
		return button{key: "c", label: "config", action: action}
	case ActionZed:
		return button{key: "z", label: "zed", action: action}
	case ActionPush:
		return button{key: "p", label: "push", action: action}
	case ActionFetch:
		return button{key: "f", label: "fetch", action: action}
	case ActionGitPush:
		return button{key: "P", label: "git push", action: action}
	case ActionMount:
		return button{key: "M", label: "mount", action: action}
	case ActionUnmount:
		return button{key: "U", label: "unmount", action: action}
	case actReview:
		if vm.Running() {
			return button{key: "m", label: "review & merge", action: action}
		}
		return button{key: "m", label: "review (last fetch)", action: action}
	default:
		return button{key: "?", label: action, action: action}
	}
}

// overviewHelp returns the help content. Without Zed (see Options.WithoutZed), the help says
// why instead of offering it.
func (o *Overview) overviewHelp() []string {
	zed := "z open in Zed"
	if o.withoutZed {
		zed = "no Zed over SSH"
	}
	return []string{
		"",
		" Panels   1 VMs · 2 details · 3 output · tab / ←→ switch · mouse click",
		" Move     ↑↓ (j/k) select VM / scroll output · pgup/pgdn · mouse wheel",
		"",
		" VM       S start / stop · R restart (option: rebuild) · s shell · " + zed,
		"          c edit local config override · stop and restart ask first",
		"          T finish start: setup of a running VM whose start was cancelled or failed",
		"          a cancel the running start, build, fetch, push or zed (like Ctrl-C)",
		"          stopped VM: b build (options: no cache, pull) · D destroy (option: start fresh)",
		" Mounts   M mount a host folder read-only at /mnt/host/<name> until the VM stops",
		"          U unmount one (option: force; the in-use check runs in the VM and is advisory)",
		" Git      p push (current branch) · f fetch · m / enter: fetch, review and merge",
		"          after merging a VM branch the host has no branch for: asks to push the host branch",
		"          and switch the VM to it (kastl push --switch; only if the VM loses nothing)",
		"          P git push of the host branch to its upstream (origin), after confirmation, on the terminal",
		"          list: ✎ uncommitted changes in the VM · ✎h on the host (p and P push commits only)",
		"          ↓? VM commits not fetched yet (f) · ↓n fetched VM commits to review (m)",
		"          ↓br fetched VM commits on another VM branch ([2]; m offers those without a host branch, asks if several)",
		"          ↑n host commits to push (p) · ↑new current branch not in the VM yet (p) · ⚠ guest warnings",
		"          ↑tag host tags on the current branch not in the VM yet (p)",
		"          ⇡n host commits not pushed to the upstream (P) · ⇡new branch not pushed yet (P)",
		"          ⟲n backups with VM commits on no branch (kastl backups: show, restore, prune)",
		"          ⚙ local config override (⚙! = invalid) · ↻ changed settings, restart (R) to apply",
		" Output   l switch: action output / daemon log / console log, then both of the previous boot (selected VM)",
		"          y copy all of [3] to the clipboard (OSC 52, if the terminal supports it)",
		" Mouse    ! release the mouse to select text without Shift · ! again takes it back",
		" Host     x prune (preview, then confirm) · r refresh",
		" Quit     q",
		"",
		" Actions run in the background, one per VM at a time; their output appears in [3].",
		" Destroy, prune, stop and restart cannot be cancelled: stopping halfway helps nobody.",
		" The key bar shows only the actions available for the selected VM.",
		"",
		" Press any key or click to close.",
	}
}

// humanSize formats a byte count with binary units.
func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// humanDuration formats an uptime coarsely, e.g. "45s", "12m", "3h05m", "2d 4h".
func humanDuration(d time.Duration) string {
	d = max(d, 0)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// orDash returns s or "-".
func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// quitDialog renders the confirmation to cancel the running jobs and quit, and returns it
// with its buttons and their row.
func (o *Overview) quitDialog() (string, []button, int) {
	accent := lipgloss.NewStyle().Foreground(o.pal.accent).Bold(true)
	body := []string{"Still running: " + accent.Render(strings.Join(o.runningJobNames(), ", ")) + ".",
		"Cancel them like Ctrl-C and quit when they ended?"}
	return dialog("Quit", body,
		[]button{{key: "y", label: "Cancel and quit", action: actConfirm}, {key: "n", label: "Keep running", action: actCancel}},
		o.width, o.height-2, 1, o.pal)
}
