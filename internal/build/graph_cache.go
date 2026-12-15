package build

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"fazel/internal/cache"
)

// Worktrees with identical MODULE and BUILD files can still need different
// graphs. A leading zero distinguishes the lookup index from a JSON graph.
type graphIndex struct {
	Paths      []string
	LockDigest string            `json:",omitempty"`
	Facts      map[string]string `json:",omitempty"`
}

func (a *analyzer) saveGraph(store cache.Store, key string, data []byte) {
	if len(a.watched) == 0 && len(a.graph.ExtensionFacts) == 0 {
		store.Put(key, data)
		return
	}
	index := graphIndex{Facts: a.graph.ExtensionFacts}
	if len(index.Facts) != 0 {
		index.LockDigest = a.repos.lockDigest
	}
	for name := range a.watched {
		index.Paths = append(index.Paths, name)
	}
	slices.Sort(index.Paths)
	raw, _ := json.Marshal(index)
	store.Put(cache.Key("watched-graph", []any{key, a.watched, index.Facts}), data)
	store.Put(key, append([]byte{0}, raw...))
}

// Hash an unchanged lock once. If Bazel rewrote it, compare just the facts
// seen by the extensions. An explicit ctx.read of the same file is still
// validated in full via Paths.
func (index *graphIndex) refreshFacts() bool {
	if len(index.Facts) == 0 {
		return true
	}
	data, digest, err := readModuleLock()
	if err != nil {
		return false
	}
	if digest != index.LockDigest {
		facts, err := parseLockFacts(data)
		if err != nil {
			return false
		}
		for name := range index.Facts {
			index.Facts[name] = cache.Digest(facts[name])
		}
		index.LockDigest = digest
	}
	return true
}

func (a *analyzer) cachedGraph(store cache.Store, key string) (graph, bool) {
	if a.progress != nil {
		defer a.progress.Activity("Checking analysis cache")()
	}
	data, ok := store.Get(key)
	if !ok || len(data) == 0 {
		return graph{}, false
	}
	var observed map[string]string
	var index graphIndex
	if data[0] == 0 {
		if json.Unmarshal(data[1:], &index) != nil || !index.refreshFacts() {
			return graph{}, false
		}
		if len(index.Paths) != 0 {
			observed = make(map[string]string, len(index.Paths))
		}
		for _, name := range index.Paths {
			if name == moduleLock && len(index.Facts) != 0 {
				observed[name] = index.LockDigest
				continue
			}
			if !validTargetName(name) || strings.HasPrefix(name, "external/") {
				return graph{}, false
			}
			src, err := os.ReadFile(name)
			switch {
			case err == nil:
				observed[name] = cache.Digest(src)
			case os.IsNotExist(err):
				observed[name] = ""
			default:
				return graph{}, false
			}
		}
		data, ok = store.Get(cache.Key("watched-graph", []any{key, observed, index.Facts}))
		if !ok {
			return graph{}, false
		}
	}
	// A previous graph may have watched different paths. The index is
	// only a lookup hint; validate every dependency of the selected graph.
	g, ok := decodeGraph(data)
	return g, ok && maps.Equal(g.ExtensionFacts, index.Facts) && a.matches(g, observed)
}

// Store each shared header set once. Compiler and linker command lines
// reference the same flags and object paths across many binaries. Encode
// these strings as IDs into Sources followed by the remaining Words.
type graphRecord struct {
	graph
	Words          []string                  `json:",omitempty"`
	Commands       map[int][]byte            `json:",omitempty"`
	ArchiveMembers map[string][]byte         `json:",omitempty"`
	HeaderSets     [][]byte                  `json:",omitempty"`
	HeaderDigests  []string                  `json:",omitempty"`
	VirtualHeaders map[int]map[string]string `json:",omitempty"`
	CompileHeaders map[int]int               `json:",omitempty"`
	Literals       [][2]int                  `json:",omitempty"` // action index, byte count
	RepoFiles      []rawRepoFile             `json:",omitempty"`
}

// The Sources vector already identifies every member of a deferred archive
// in order. For large SDKs store just the mode and binary digest per member.
const memberSize = 4 + sha256.Size

func (r *graphRecord) packArchiveMembers() error {
	for name, repo := range r.Repositories {
		if len(repo.Deferred) <= 32 {
			continue
		}
		if r.ArchiveMembers == nil {
			r.ArchiveMembers = make(map[string][]byte)
			r.Repositories = maps.Clone(r.Repositories)
		}
		r.ArchiveMembers[name] = make([]byte, 0, len(repo.Deferred)*memberSize)
	}
	if len(r.ArchiveMembers) == 0 {
		return nil
	}
	for _, file := range r.Sources {
		name, rel := splitRepository(file)
		if data, ok := r.ArchiveMembers[name]; ok {
			in := r.Repositories[name].Deferred[rel]
			data = binary.LittleEndian.AppendUint32(data, uint32(in.Mode))
			var err error
			data, err = hex.AppendDecode(data, []byte(in.Digest))
			if err != nil || len(in.Digest) != 2*sha256.Size {
				return fmt.Errorf("invalid archive digest for %s", file)
			}
			r.ArchiveMembers[name] = data
		}
	}
	for name := range r.ArchiveMembers {
		clone := *r.Repositories[name]
		clone.Deferred = nil
		r.Repositories[name] = &clone
	}
	return nil
}

func (r *graphRecord) unpackArchiveMembers() bool {
	for name, data := range r.ArchiveMembers {
		repo := r.Repositories[name]
		if repo == nil || !repo.Archive.pinned() || repo.Deferred != nil || len(data) == 0 || len(data)%memberSize != 0 {
			return false
		}
		repo.Deferred = make(map[string]archiveInput, len(data)/memberSize)
	}
	for _, file := range r.Sources {
		name, rel := splitRepository(file)
		if data, ok := r.ArchiveMembers[name]; ok {
			if len(data) < memberSize {
				return false
			}
			mode := os.FileMode(binary.LittleEndian.Uint32(data))
			if mode != os.ModeDir|0555 && mode&^0111 != 0444 {
				return false
			}
			r.Repositories[name].Deferred[rel] = archiveInput{Mode: mode, Digest: hex.EncodeToString(data[4:memberSize])}
			r.ArchiveMembers[name] = data[memberSize:]
		}
	}
	for _, data := range r.ArchiveMembers {
		if len(data) != 0 {
			return false
		}
	}
	return true
}

type rawRepoFile struct {
	Repo, Name string
	Size       int
}

// A generated module can contribute hundreds of small Go files. Once the
// base64 overhead outweighs a file record, store its bytes outside JSON.
const rawRepoThreshold = 1 << 10

// Avoid decoding another copy of generated source on every graph hit.
// Clone only the maps we change: execution still needs the original files.
func (r *graphRecord) packRepoFiles() int {
	total := 0
	for repo, src := range r.Repositories {
		var packed *repository
		for name, file := range src.Generated {
			if len(file.Data) < rawRepoThreshold {
				continue
			}
			if packed == nil {
				if len(r.RepoFiles) == 0 {
					r.Repositories = maps.Clone(r.Repositories)
				}
				clone := *src
				clone.Generated = maps.Clone(src.Generated)
				packed = &clone
				r.Repositories[repo] = packed
			}
			total += len(file.Data)
			r.RepoFiles = append(r.RepoFiles, rawRepoFile{repo, name, len(file.Data)})
			file.Data = nil
			packed.Generated[name] = file
		}
	}
	slices.SortFunc(r.RepoFiles, func(a, b rawRepoFile) int {
		if a.Repo != b.Repo {
			return strings.Compare(a.Repo, b.Repo)
		}
		return strings.Compare(a.Name, b.Name)
	})
	return total
}

// Avoid quoting and parsing entire generated files as JSON. The cache
// checksum covers the metadata and the concatenated literal bytes together.
const largeLiteral = 16 << 10

func encodeGraph(g graph) ([]byte, error) {
	record := graphRecord{graph: g}
	rawSize := record.packRepoFiles()
	if err := record.packArchiveMembers(); err != nil {
		return nil, err
	}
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
		// Starlark SDK builders can also repeat thousands of input paths.
		packCommand := len(a.Args) > 0 && (len(a.Inputs) >= 64 || a.Run == nil && (a.Args[0] == "gcc" || a.Args[0] == "ar" ||
			strings.HasSuffix(a.Args[0], "/bin/java") || strings.HasSuffix(a.Args[0], "/protoc")))
		literal := a.Text != nil && len(a.Text.Content) >= largeLiteral
		if (packCommand || literal) && record.Commands == nil && record.Literals == nil {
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
		if packCommand {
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
	for _, file := range record.RepoFiles {
		data = append(data, g.Repositories[file.Repo].Generated[file.Name].Data...)
	}
	return data, nil
}

func decodeGraph(data []byte) (graph, bool) {
	var record graphRecord
	metadata, raw, _ := bytes.Cut(data, []byte{0})
	if json.Unmarshal(metadata, &record) != nil {
		return graph{}, false
	}
	if len(record.ArchiveMembers) != 0 && !record.unpackArchiveMembers() {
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
	for _, entry := range record.RepoFiles {
		repo := record.Repositories[entry.Repo]
		if repo == nil || entry.Size < rawRepoThreshold || entry.Size > len(raw) {
			return graph{}, false
		}
		file, ok := repo.Generated[entry.Name]
		if !ok || file.Data != nil {
			return graph{}, false
		}
		file.Data, raw = raw[:entry.Size:entry.Size], raw[entry.Size:]
		repo.Generated[entry.Name] = file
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
