package gitproto

import (
	"bufio"
	"io"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/sideband"
)

// output is the server→client stream after negotiation. With side-band the
// data goes on band 1 and messages on band 2; without it, data is written raw
// and messages go to stderr (which SSH shows to the user) or nowhere.
type output struct {
	raw    io.Writer
	mux    *sideband.Muxer // nil without side-band
	data   *bufio.Writer   // batches small writes into full packets
	stderr io.Writer       // used for messages when there's no side-band
	quiet  bool            // client sent no-progress
}

func newOutput(w, stderr io.Writer, caps *capability.List) *output {
	o := &output{raw: w, stderr: stderr}
	switch {
	case caps.Supports(capability.Sideband64k):
		o.mux = sideband.NewMuxer(sideband.Sideband64k, w)
	case caps.Supports(capability.Sideband):
		o.mux = sideband.NewMuxer(sideband.Sideband, w)
	}
	o.quiet = caps.Supports(capability.NoProgress)
	if o.mux != nil {
		// Slightly under one 64k packet so each flush is a single packet.
		o.data = bufio.NewWriterSize(o.mux, 65000)
	} else {
		o.data = bufio.NewWriterSize(w, 64*1024)
	}
	return o
}

// Write sends data (band 1 with side-band).
func (o *output) Write(p []byte) (int, error) { return o.data.Write(p) }

// Message sends a human-readable line ("remote: ..." on the client). It is
// dropped if the client asked for no-progress and important is false.
func (o *output) Message(msg string, important bool) {
	if o.quiet && !important {
		return
	}
	if len(msg) == 0 || msg[len(msg)-1] != '\n' {
		msg += "\n"
	}
	if o.mux != nil {
		// Data and messages share one stream; keep their order.
		_ = o.data.Flush()
		_, _ = o.mux.WriteChannel(sideband.ProgressMessage, []byte(msg))
		return
	}
	if o.stderr != nil {
		_, _ = io.WriteString(o.stderr, msg)
	}
}

// Fatal sends an error message on band 3 (side-band) or stderr.
func (o *output) Fatal(msg string) {
	if o.mux != nil {
		_ = o.data.Flush()
		_, _ = o.mux.WriteChannel(sideband.ErrorMessage, []byte(msg+"\n"))
		return
	}
	if o.stderr != nil {
		_, _ = io.WriteString(o.stderr, msg+"\n")
	}
}

// Close flushes buffered data and, with side-band, ends the stream with a
// flush-pkt as git expects.
func (o *output) Close() error {
	if err := o.data.Flush(); err != nil {
		return err
	}
	if o.mux != nil {
		return pktline.NewEncoder(o.raw).Flush()
	}
	return nil
}
