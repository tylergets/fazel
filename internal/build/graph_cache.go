package build

import (
	"encoding/binary"
	"encoding/json"
)

// A single transitive header can occur in thousands of compile actions.
// Store each ordered list once. IDs first index Sources, then Generated
// so one generated header doesn't force all paths back into every action.
type graphRecord struct {
	graph
	Generated      []string                  `json:",omitempty"`
	HeaderSets     [][]byte                  `json:",omitempty"`
	VirtualHeaders map[int]map[string]string `json:",omitempty"`
	CompileHeaders map[int]int               `json:",omitempty"`
}

func encodeGraph(g graph) ([]byte, error) {
	record := graphRecord{graph: g}
	var ids map[string]uint64
	var sets map[string]int
	for i := range g.Actions {
		headers := g.Actions[i].headers
		if headers == nil {
			continue
		}
		if ids == nil {
			ids = make(map[string]uint64, len(g.Sources))
			for j, name := range g.Sources {
				ids[name] = uint64(j)
			}
			sets = make(map[string]int)
			record.CompileHeaders = make(map[int]int)
		}
		if set, ok := sets[headers.digest]; ok {
			record.CompileHeaders[i] = set
			continue
		}
		buf := make([]byte, 0, 2*len(headers.names))
		for _, name := range headers.names {
			id, ok := ids[name]
			if !ok {
				id = uint64(len(g.Sources) + len(record.Generated))
				ids[name] = id
				record.Generated = append(record.Generated, name)
			}
			buf = binary.AppendUvarint(buf, id)
		}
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
	sets := make([]*compileHeaders, len(record.HeaderSets))
	for i, buf := range record.HeaderSets {
		if len(buf) == 0 {
			return graph{}, false
		}
		inputs := make([]string, 0, len(buf))
		for len(buf) > 0 {
			id, n := binary.Uvarint(buf)
			if n <= 0 || id >= uint64(len(record.Sources)+len(record.Generated)) {
				return graph{}, false
			}
			if id < uint64(len(record.Sources)) {
				inputs = append(inputs, record.Sources[id])
			} else {
				inputs = append(inputs, record.Generated[int(id)-len(record.Sources)])
			}
			buf = buf[n:]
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
