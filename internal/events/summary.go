package events

import (
	"fmt"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/indrora/superfund/internal/gitutil"
)

// Summary renders an event's payload as one human-readable line, for
// `functl log` and the web event pages. Unknown or undecodable payloads fall
// back to the raw JSON, so nothing is ever hidden.
func (e Event) Summary() string {
	switch {
	case e.Type == TypePush:
		var d PushData
		if err := e.Decode(&d); err == nil {
			return summarizePush(d)
		}
	case e.Type == TypeMirrorSync:
		var d MirrorSyncData
		if err := e.Decode(&d); err == nil {
			return summarizeMirrorSync(d)
		}
	case e.Type == TypeHookRun:
		var d HookRunData
		if err := e.Decode(&d); err == nil {
			return summarizeHookRun(d)
		}
	case e.Type == TypeHookSkipped:
		var d HookSkipData
		if err := e.Decode(&d); err == nil {
			return fmt.Sprintf("%s at %s: %s not run (%s)", plumbing.ReferenceName(d.Ref).Short(), short(d.SHA), d.Script, d.Reason)
		}
	case e.Type == TypeKeyAdd || e.Type == TypeKeyDel:
		var d KeyData
		if err := e.Decode(&d); err == nil {
			if d.Comment != "" {
				return fmt.Sprintf("%s (%s)", d.Fingerprint, d.Comment)
			}
			return d.Fingerprint
		}
	default:
		var d ChangeData
		if len(e.Data) > 0 && e.Decode(&d) == nil && (d != ChangeData{}) {
			return summarizeChange(d)
		}
	}
	return string(e.Data)
}

func summarizePush(d PushData) string {
	parts := make([]string, 0, len(d.Commands))
	for _, c := range d.Commands {
		ref := plumbing.ReferenceName(c.Ref).Short()
		switch c.Kind {
		case KindCreate:
			parts = append(parts, fmt.Sprintf("%s created at %s", ref, short(c.New)))
		case KindDelete:
			parts = append(parts, fmt.Sprintf("%s deleted (was %s)", ref, short(c.Old)))
		default:
			parts = append(parts, fmt.Sprintf("%s %s %s..%s", ref, c.Kind, short(c.Old), short(c.New)))
		}
	}
	s := strings.Join(parts, "; ")
	if d.Created {
		s = "new repository; " + s
	}
	return s
}

func summarizeHookRun(d HookRunData) string {
	s := fmt.Sprintf("%s at %s: ", plumbing.ReferenceName(d.Ref).Short(), short(d.SHA))
	switch {
	case d.Error != "":
		s += "failed to run: " + d.Error
	case d.TimedOut:
		s += "timed out after " + d.Duration
	default:
		s += fmt.Sprintf("exit %d in %s", d.Exit, d.Duration)
	}
	return s
}

func summarizeMirrorSync(d MirrorSyncData) string {
	if d.Error != "" {
		return "failed: " + d.Error
	}
	if !d.Changed() {
		return "up to date (" + d.Duration + ")"
	}
	var parts []string
	add := func(label string, refs []string) {
		if len(refs) > 0 {
			parts = append(parts, label+" "+strings.Join(refs, ", "))
		}
	}
	add("added", d.Added)
	add("updated", d.Updated)
	add("rewritten", d.Rewritten)
	add("deleted", d.Deleted)
	add("timestamped", d.Timestamps)
	if d.Head != "" {
		parts = append(parts, "HEAD → "+d.Head)
	}
	return strings.Join(parts, "; ") + " (" + d.Duration + ")"
}

func summarizeChange(d ChangeData) string {
	var b strings.Builder
	if d.Field != "" {
		b.WriteString(d.Field)
		b.WriteString(": ")
	}
	switch {
	case d.Before != "" && d.After != "":
		fmt.Fprintf(&b, "%s → %s", d.Before, d.After)
	case d.After != "":
		b.WriteString(d.After)
	case d.Before != "":
		fmt.Fprintf(&b, "was %s", d.Before)
	}
	if d.Note != "" {
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		fmt.Fprintf(&b, "(%s)", d.Note)
	}
	return b.String()
}

// short abbreviates a hash the way the web UI does.
func short(h string) string { return gitutil.ShortHash(h) }
