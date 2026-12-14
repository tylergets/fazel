package build

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"slices"
	"strings"
)

// Store each shared header set once. Compiler and linker command lines
// reference the same flags and object paths across many binaries. Encode
// these strings as IDs into Sources followed by the remaining Words.
type graphRecord struct {
	graph
	Words          []string                  `json:",omitempty"`
	Commands       map[int][]byte            `json:",omitempty"`
	HeaderSets     [][]byte                  `json:",omitempty"`
	HeaderDigests  []string                  `json:",omitempty"`
	VirtualHeaders map[int]map[string]string `json:",omitempty"`
	CompileHeaders map[int]int               `json:",omitempty"`
	Literals       [][2]int                  `json:",omitempty"` // action index, byte count
}

// Avoid quoting and parsing entire generated files as JSON. The cache
// checksum covers the metadata and the concatenated literal bytes together.
const largeLiteral = 16 << 10

func encodeGraph(g graph) ([]byte, error) {
	record := graphRecord{graph: g}
	rawSize := 0
	var ids map[string]uint64
	var sets map[string]int
	pack := func(buf []byte, words []string) []byte {
		if ids == nil {
			ids = make(map[string]uint64, len(g.Sources))
			for j, name := range g.Sources {
				ids[name] = uint64(j)
			}
		}
		for _, name := range words {
			id, ok := ids[name]
			if !ok {
				id = uint64(len(g.Sources) + len(record.Words))
				ids[name] = id
				record.Words = append(record.Words, name)
			}
			buf = binary.AppendUvarint(buf, id)
		}
		return buf
	}
	for i := range g.Actions {
		a := &g.Actions[i]
		// Descriptor and language generators repeat the same transitive
		// sources and import mappings, especially in large proto diamonds.
		compile := len(a.Args) > 0 && a.Run == nil && (a.Args[0] == "gcc" || a.Args[0] == "ar" ||
			strings.HasSuffix(a.Args[0], "/bin/java") || strings.HasSuffix(a.Args[0], "/protoc"))
		literal := a.Text != nil && len(a.Text.Content) >= largeLiteral
		if (compile || literal) && record.Commands == nil && record.Literals == nil {
			record.Actions = slices.Clone(g.Actions)
		}
		if literal {
			text := *a.Text
			size := len(text.Content)
			record.Literals = append(record.Literals, [2]int{i, size})
			rawSize += size
			text.Content = ""
			record.Actions[i].Text = &text
		}
		if compile {
			if record.Commands == nil {
				record.Commands = make(map[int][]byte)
			}
			buf := binary.AppendUvarint(make([]byte, 0, 2*(len(a.Inputs)+len(a.Args))), uint64(len(a.Inputs)))
			record.Commands[i] = pack(pack(buf, a.Inputs), a.Args)
			record.Actions[i].Inputs, record.Actions[i].Args = nil, nil
		}
		headers := a.headers
		if headers == nil {
			continue
		}
		if sets == nil {
			sets = make(map[string]int)
			record.CompileHeaders = make(map[int]int)
		}
		if set, ok := sets[headers.digest]; ok {
			record.CompileHeaders[i] = set
			continue
		}
		buf := pack(make([]byte, 0, 2*len(headers.names)), headers.names)
		sets[headers.digest] = len(record.HeaderSets)
		if len(headers.virtual) != 0 {
			if record.VirtualHeaders == nil {
				record.VirtualHeaders = make(map[int]map[string]string)
			}
			record.VirtualHeaders[len(record.HeaderSets)] = headers.virtual
		}
		record.CompileHeaders[i] = len(record.HeaderSets)
		record.HeaderSets = append(record.HeaderSets, buf)
		record.HeaderDigests = append(record.HeaderDigests, headers.digest)
	}
	data, err := json.Marshal(record)
	if err != nil || rawSize == 0 {
		return data, err
	}
	data = append(slices.Grow(data, rawSize+1), 0)
	for _, literal := range record.Literals {
		data = append(data, g.Actions[literal[0]].Text.Content...)
	}
	return data, nil
}

func decodeGraph(data []byte) (graph, bool) {
	var record graphRecord
	metadata, raw, _ := bytes.Cut(data, []byte{0})
	if json.Unmarshal(metadata, &record) != nil {
		return graph{}, false
	}
	prev := -1
	for _, literal := range record.Literals {
		i, n := literal[0], literal[1]
		if i <= prev || i >= len(record.Actions) || record.Actions[i].Text == nil || n < largeLiteral || n > len(raw) {
			return graph{}, false
		}
		record.Actions[i].Text.Content = string(raw[:n])
		raw, prev = raw[n:], i
	}
	if len(raw) != 0 {
		return graph{}, false
	}
	unpack := func(buf []byte) []string {
		inputs := make([]string, 0, len(buf))
		for len(buf) > 0 {
			id, n := binary.Uvarint(buf)
			if n <= 0 || id >= uint64(len(record.Sources)+len(record.Words)) {
				return nil
			}
			if id < uint64(len(record.Sources)) {
				inputs = append(inputs, record.Sources[id])
			} else {
				inputs = append(inputs, record.Words[int(id)-len(record.Sources)])
			}
			buf = buf[n:]
		}
		return inputs
	}
	for i, buf := range record.Commands {
		count, n := binary.Uvarint(buf)
		if n <= 0 || i < 0 || i >= len(record.Actions) {
			return graph{}, false
		}
		words := unpack(buf[n:])
		if count >= uint64(len(words)) {
			return graph{}, false
		}
		record.Actions[i].Inputs = words[:count:count]
		record.Actions[i].Args = words[count:]
	}
	sets := make([]*compileHeaders, len(record.HeaderSets))
	if len(record.HeaderDigests) != len(sets) {
		return graph{}, false
	}
	for i, buf := range record.HeaderSets {
		inputs := unpack(buf)
		if len(inputs) == 0 || len(record.HeaderDigests[i]) != 64 {
			return graph{}, false
		}
		// The graph checksum covers both the ordered paths and the digest.
		// Avoid JSON encoding and hashing the expanded header paths again.
		sets[i] = &compileHeaders{names: inputs, virtual: record.VirtualHeaders[i], digest: record.HeaderDigests[i]}
	}
	for i := range record.Actions {
		a := &record.Actions[i]
		if a.Depfile == "" {
			continue
		}
		id, ok := record.CompileHeaders[i]
		if !ok || id < 0 || id >= len(sets) || len(a.Inputs) != 1 {
			return graph{}, false
		}
		a.headers = sets[id]
	}
	return record.graph, true
}
