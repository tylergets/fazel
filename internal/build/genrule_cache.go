package build

import (
	"bytes"
	"compress/flate"
	"encoding/binary"
	"io"
)

// Expanded genrule commands repeat their input and output paths verbatim.
// Keep large batches in a single compressed stream, leaving scripts, tools
// with runfiles and all other action metadata in the usual graph record.
type packedGenrules struct {
	Count, Size, Raw int
}

const (
	maxGenruleBytes = 128 << 20
	maxGenrules     = 1 << 20
)

func (a *action) plainGenrule() bool {
	return a.Command != "" && a.Run == nil && a.Script == "" && a.Args == nil && a.Text == nil &&
		a.Link == 0 && a.LinkTarget == "" && !a.Directory && a.Trees == nil && a.Depfile == "" &&
		!a.NoCache && !a.NoRemote && !a.NoSandbox && a.headers == nil &&
		(a.Inputs == nil || len(a.Inputs) != 0) && len(a.Outputs) != 0
}

func (r *graphRecord) packGenrules() []byte {
	const minCount = 128
	if len(r.Actions) < minCount {
		return nil
	}
	var p packedGenrules
	for i := range r.Actions {
		if r.Actions[i].plainGenrule() {
			p.Count++
		}
	}
	if p.Count < minCount || p.Count > maxGenrules {
		return nil
	}
	other := make([]action, 0, len(r.Actions)-p.Count)
	var dst bytes.Buffer
	w, _ := flate.NewWriter(&dst, flate.BestSpeed)
	var buf []byte
	for i := range r.Actions {
		a := &r.Actions[i]
		if !a.plainGenrule() {
			other = append(other, *a)
			continue
		}
		// Include the original ordinal so interleaved declarations retain
		// their topological order and all graph indexes remain valid.
		buf = binary.AppendUvarint(buf[:0], uint64(i))
		buf = binary.AppendUvarint(buf, uint64(len(a.Inputs)))
		buf = binary.AppendUvarint(buf, uint64(len(a.Outputs)))
		buf = binary.AppendUvarint(buf, uint64(len(a.Command)))
		buf = append(buf, a.Command...)
		for _, paths := range [][]string{a.Inputs, a.Outputs} {
			for _, path := range paths {
				buf = binary.AppendUvarint(buf, uint64(len(path)))
				buf = append(buf, path...)
			}
		}
		p.Raw += len(buf)
		if p.Raw > maxGenruleBytes {
			return nil
		}
		if _, err := w.Write(buf); err != nil {
			return nil
		}
	}
	if w.Close() != nil {
		return nil
	}
	p.Size = dst.Len()
	r.Genrules, r.Actions = &p, other
	return dst.Bytes()
}

// The enclosing cache checksum covers the compressed stream. Validate its
// framing before allocating the action table or indexing the other actions.
func (r *graphRecord) unpackGenrules(data []byte) bool {
	p := r.Genrules
	// Four varints, a command byte and one length-prefixed output at minimum.
	if p.Raw <= 0 || p.Raw > maxGenruleBytes || p.Count <= 0 || p.Count > min(maxGenrules, p.Raw/7) {
		return false
	}
	src := bytes.NewReader(data)
	z := flate.NewReader(src)
	defer z.Close()
	buf := bytes.NewBuffer(make([]byte, 0, p.Raw+bytes.MinRead))
	if n, err := buf.ReadFrom(io.LimitReader(z, int64(p.Raw)+1)); err != nil || n != int64(p.Raw) || src.Len() != 0 {
		return false
	}
	// An ordinal can exceed the stream size in a mixed-language graph.
	// Check counts and lengths against the remaining bytes before use.
	number := func() int {
		n, err := binary.ReadUvarint(buf)
		if err != nil || n > uint64(max(p.Raw, len(r.Actions)+p.Count)) {
			return -1
		}
		return int(n)
	}
	actions := make([]action, len(r.Actions)+p.Count)
	pos, other := 0, r.Actions
	for range p.Count {
		i, inputs, outputs, size := number(), number(), number(), number()
		if i < pos || i >= len(actions) || i-pos > len(other) || inputs < 0 || outputs <= 0 ||
			size <= 0 || size > buf.Len() || inputs+outputs > (buf.Len()-size)/2 {
			return false
		}
		copy(actions[pos:i], other[:i-pos])
		other, pos = other[i-pos:], i+1
		a := &actions[i]
		a.Command = string(buf.Next(size))
		paths := make([]string, inputs+outputs)
		for j := range paths {
			n := number()
			if n <= 0 || n > buf.Len() {
				return false
			}
			paths[j] = string(buf.Next(n))
		}
		if inputs != 0 { // preserve nil inputs in action keys
			a.Inputs = paths[:inputs:inputs]
		}
		a.Outputs = paths[inputs:]
	}
	if buf.Len() != 0 || len(other) != len(actions)-pos {
		return false
	}
	copy(actions[pos:], other)
	r.Actions = actions
	return true
}
