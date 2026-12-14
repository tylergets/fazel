package build

import (
	"encoding/binary"
	"encoding/json"
	"slices"
)

// Store each shared header set once. Compiler and linker command lines
// reference the same flags and object paths across many binaries. Encode
// these strings as IDs into Sources followed by the remaining Words.
type graphRecord struct {
	graph
	Words          []string                  `json:",omitempty"`
	Commands       map[int][]byte            `json:",omitempty"`
	HeaderSets     [][]byte                  `json:",omitempty"`
	VirtualHeaders map[int]map[string]string `json:",omitempty"`
	CompileHeaders map[int]int               `json:",omitempty"`
}

func encodeGraph(g graph) ([]byte, error) {
	record := graphRecord{graph: g}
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
		if len(a.Args) > 0 && a.Run == nil && (a.Args[0] == "gcc" || a.Args[0] == "ar") {
			if record.Commands == nil {
				record.Commands = make(map[int][]byte)
				record.Actions = slices.Clone(g.Actions)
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
	}
	return json.Marshal(record)
}

func decodeGraph(data []byte) (graph, bool) {
	var record graphRecord
	if json.Unmarshal(data, &record) != nil {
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
	for i, buf := range record.HeaderSets {
		inputs := unpack(buf)
		if len(inputs) == 0 {
			return graph{}, false
		}
		sets[i] = newCompileHeaders(inputs, record.VirtualHeaders[i])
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
