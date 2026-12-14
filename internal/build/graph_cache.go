package build

import (
	"encoding/binary"
	"encoding/json"
	"slices"
)

// A single transitive header can occur in thousands of compile actions.
// Refer to the existing source table on disk, keeping the execution graph
// and action keys independent of the order targets were requested in.
type graphRecord struct {
	graph
	CompileInputs map[int][]byte `json:",omitempty"`
}

func encodeGraph(g graph) ([]byte, error) {
	record := graphRecord{graph: g}
	var ids map[string]uint64
	for i := range g.Actions {
		a := &g.Actions[i]
		if a.Depfile == "" {
			continue
		}
		if ids == nil {
			ids = make(map[string]uint64, len(g.Sources))
			for j, name := range g.Sources {
				ids[name] = uint64(j)
			}
			record.Actions = slices.Clone(g.Actions)
			record.CompileInputs = make(map[int][]byte)
		}
		buf := make([]byte, 0, 2*len(a.Inputs))
		for _, name := range a.Inputs {
			id, ok := ids[name]
			if !ok {
				// A generated header isn't a source. Keep the original list.
				buf = nil
				break
			}
			buf = binary.AppendUvarint(buf, id)
		}
		if buf != nil {
			record.CompileInputs[i] = buf
			record.Actions[i].Inputs = nil
		}
	}
	return json.Marshal(record)
}

func decodeGraph(data []byte) (graph, bool) {
	var record graphRecord
	if json.Unmarshal(data, &record) != nil {
		return graph{}, false
	}
	for i, buf := range record.CompileInputs {
		if i < 0 || i >= len(record.Actions) || len(buf) == 0 {
			return graph{}, false
		}
		inputs := make([]string, 0, len(buf))
		for len(buf) > 0 {
			id, n := binary.Uvarint(buf)
			if n <= 0 || id >= uint64(len(record.Sources)) {
				return graph{}, false
			}
			inputs = append(inputs, record.Sources[id])
			buf = buf[n:]
		}
		record.Actions[i].Inputs = inputs
	}
	return record.graph, true
}
