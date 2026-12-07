package gitproto

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/revlist"
	"github.com/go-git/go-git/v5/plumbing/storer"
)

// UploadStats describes one upload-pack run, for logging.
type UploadStats struct {
	Wants   int // 0 means the client only listed refs
	Commons int // "have" lines we recognised
	Objects int // objects sent
}

// uploadCaps are advertised by upload-pack.
func uploadCaps() *capability.List {
	c := capability.NewList()
	_ = c.Set(capability.OFSDelta)
	_ = c.Set(capability.Sideband64k)
	_ = c.Set(capability.Sideband)
	_ = c.Set(capability.NoProgress)
	_ = c.Set(capability.Agent, Agent)
	return c
}

// AdvertiseUpload writes only the upload-pack ref advertisement (for the
// smart-HTTP info/refs request, which is stateless).
func AdvertiseUpload(st storer.Storer, w io.Writer) error {
	ar, _, err := advertisement(st, uploadCaps(), true)
	if err != nil {
		return err
	}
	return ar.Encode(w)
}

// UploadOptions adapts UploadPack to a transport.
type UploadOptions struct {
	// Advertise sends the ref advertisement first. SSH does; a smart-HTTP
	// POST doesn't (the advertisement came from a separate GET).
	Advertise bool
	// Stateless is smart-HTTP's mode: a request may end after a flush
	// without "done". That round is answered (ACK/NAK) and UploadPack
	// returns; the client sends a fresh request for the next round.
	Stateless bool
}

// SSHUpload is UploadOptions for a stateful stream (SSH).
var SSHUpload = UploadOptions{Advertise: true}

// HTTPUpload is UploadOptions for a smart-HTTP POST.
var HTTPUpload = UploadOptions{Stateless: true}

// UploadPack serves one git-upload-pack session: advertise refs, read wants,
// negotiate common history, send a packfile.
//
// Negotiation follows the protocol's plain (non-multi_ack) rules: ACK the
// first common commit, NAK at each flush until then, and after "done" send a
// final NAK only if nothing was common. Objects reachable from every
// recognised "have" are left out of the pack.
//
// stderr receives messages when the client didn't negotiate side-band; it may
// be nil.
func UploadPack(ctx context.Context, st storer.Storer, r io.Reader, w, stderr io.Writer, opts UploadOptions) (UploadStats, error) {
	var stats UploadStats

	// The advertisement is built even when not sent: it defines which
	// objects a client may ask for.
	ar, tips, err := advertisement(st, uploadCaps(), true)
	if err != nil {
		return stats, err
	}
	if opts.Advertise {
		if err := ar.Encode(w); err != nil {
			return stats, err
		}
	}

	sc := pktline.NewScanner(r)
	enc := pktline.NewEncoder(w)

	// --- want section --------------------------------------------------
	var (
		wants    []plumbing.Hash
		seenWant = map[plumbing.Hash]bool{}
		caps     = capability.NewList()
	)
	for {
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return stats, err
			}
			// Client hung up after the advertisement (ls-remote, or
			// nothing to fetch). Not an error.
			return stats, nil
		}
		line := sc.Bytes()
		if len(line) == 0 { // flush-pkt ends the want section
			break
		}
		s := strings.TrimSuffix(string(line), "\n")
		switch {
		case strings.HasPrefix(s, "want "):
			rest := s[len("want "):]
			hex, capStr, _ := strings.Cut(rest, " ")
			h, err := parseHash(hex)
			if err != nil {
				return stats, err
			}
			if len(wants) == 0 && capStr != "" {
				if caps, err = parseCaps(capStr); err != nil {
					return stats, err
				}
			}
			if !tips[h] {
				_ = enc.Encodef("ERR upload-pack: not our ref %s\n", h)
				return stats, protoErr("client wants unadvertised object %s", h)
			}
			if !seenWant[h] {
				seenWant[h] = true
				wants = append(wants, h)
			}
		case strings.HasPrefix(s, "shallow "), strings.HasPrefix(s, "deepen"):
			_ = enc.EncodeString("ERR shallow clones are not supported by this server\n")
			return stats, protoErr("client asked for a shallow clone")
		case strings.HasPrefix(s, "filter "):
			_ = enc.EncodeString("ERR partial clones are not supported by this server\n")
			return stats, protoErr("client asked for a partial clone")
		default:
			return stats, protoErr("unexpected line in want section: %q", s)
		}
	}
	stats.Wants = len(wants)
	if len(wants) == 0 {
		return stats, nil
	}

	// --- negotiation ---------------------------------------------------
	var (
		commons  []plumbing.Hash
		acked    bool
		sawFlush bool
	)
negotiate:
	for {
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return stats, err
			}
			if opts.Stateless && sawFlush {
				// End of one smart-HTTP round; its answer is already sent.
				stats.Commons = len(commons)
				return stats, nil
			}
			return stats, protoErr("client hung up during negotiation")
		}
		if err := ctx.Err(); err != nil {
			return stats, err
		}
		line := sc.Bytes()
		if len(line) == 0 {
			sawFlush = true
			if !acked {
				if err := enc.EncodeString("NAK\n"); err != nil {
					return stats, err
				}
			}
			continue
		}
		s := strings.TrimSuffix(string(line), "\n")
		switch {
		case s == "done":
			break negotiate
		case strings.HasPrefix(s, "have "):
			h, err := parseHash(s[len("have "):])
			if err != nil {
				return stats, err
			}
			if !hasCommit(st, h) {
				continue
			}
			commons = append(commons, h)
			if !acked {
				acked = true
				if err := enc.Encodef("ACK %s\n", h); err != nil {
					return stats, err
				}
			}
		default:
			return stats, protoErr("unexpected line during negotiation: %q", s)
		}
	}
	if !acked {
		if err := enc.EncodeString("NAK\n"); err != nil {
			return stats, err
		}
	}
	stats.Commons = len(commons)

	// --- pack ----------------------------------------------------------
	out := newOutput(w, stderr, caps)
	out.Message("Counting objects...", false)

	var exclude []plumbing.Hash
	if len(commons) > 0 {
		if exclude, err = revlist.Objects(st, commons, nil); err != nil {
			out.Fatal("upload-pack: " + err.Error())
			_ = out.Close()
			return stats, fmt.Errorf("walk haves: %w", err)
		}
	}
	objs, err := revlist.Objects(st, wants, exclude)
	if err != nil {
		out.Fatal("upload-pack: " + err.Error())
		_ = out.Close()
		return stats, fmt.Errorf("walk wants: %w", err)
	}
	stats.Objects = len(objs)
	out.Message(fmt.Sprintf("Sending %d objects", len(objs)), false)

	if err := ctx.Err(); err != nil {
		return stats, err
	}
	if _, err := packfile.NewEncoder(out, st, false).Encode(objs, 10); err != nil {
		out.Fatal("upload-pack: " + err.Error())
		_ = out.Close()
		return stats, fmt.Errorf("encode pack: %w", err)
	}
	return stats, out.Close()
}

func hasCommit(st storer.EncodedObjectStorer, h plumbing.Hash) bool {
	_, err := st.EncodedObject(plumbing.CommitObject, h)
	return err == nil
}
