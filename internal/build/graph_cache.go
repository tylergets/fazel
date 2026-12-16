package build

import (
	"bytes"
	"compress/flate"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"fazel/internal/cache"
)

// Worktrees with identical MODULE and BUILD files can still need different
// graphs. A leading zero distinguishes the lookup index from a JSON graph.
type graphIndex struct {
	Paths      []string
	LockDigest string     `json:",omitempty"`
	Facts      factInputs `json:",omitempty"`
	slot       graphSlot
	start      string
}

// A different include chain or extension can change the set of inputs
// needed to compute the key itself. Keep a few recent lookup recipes.
const maxWatchSets = 3

type graphLookup struct {
	indexes      []graphIndex
	inline       graphIndex
	inlineDigest string // before following any redirects
}

func (index graphIndex) sameWatches(other graphIndex) bool {
	return slices.Equal(index.Paths, other.Paths) && maps.EqualFunc(index.Facts, other.Facts, func(a, b factInput) bool {
		return a.Version == b.Version
	})
}

// Stable workspaces pay no extra lookup. If two checkouts collide
// on the same analysis key, split that leaf on one differing local input.
// Subsequent versions of that input go directly to their own graph. Limit
// the number of redirects (and HTTP round trips) on unrelated edits.
type graphSlot struct {
	base, leaf string
	previous   string
	packages   map[string]string
	modules    map[string]string
}

const maxGraphSplits = 3

func variantKey(key, path, digest string) string {
	return cache.Key("graph-variant", [3]string{key, path, digest})
}

func (a *analyzer) variantDigest(name string) (string, bool) {
	if pkg, ok := strings.CutPrefix(name, "//"); ok {
		if pkg != "" && (!validPath(pkg) || strings.HasPrefix(pkg, "external/")) {
			return "", false
		}
		f, err := a.lookup(pkg)
		if err != nil {
			return "", false
		}
		return f.digest, true
	}
	return watchedDigest(name)
}

func watchedDigest(name string) (string, bool) {
	if !validTargetName(name) || strings.HasPrefix(name, "external/") {
		return "", false
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return "", os.IsNotExist(err)
	}
	return cache.Digest(data), true
}

// Prefer a shared macro over a BUILD file when both changed. Only split on
// observations common to both graphs, never on an old repository mapping.
func (s *graphSlot) difference(g graph) (path, before, after string) {
	compare := func(prefix string, previous, current map[string]string) {
		for name, old := range previous {
			now, ok := current[name]
			if !ok || now == old || strings.HasPrefix(name, "external/") {
				continue
			}
			if path == "" || prefix+name < path {
				path, before, after = prefix+name, old, now
			}
		}
	}
	compare("", s.modules, g.Modules)
	if path == "" {
		compare("//", s.packages, g.Packages)
	}
	return
}

// Don't retain an old graph's command lines and generated blobs throughout
// reanalysis. Re-key the local record only if it is still the one we saw.
func (s *graphSlot) preserve(store cache.Store, key string) error {
	return store.PutStream(key, nil, func(dst io.Writer) error {
		var digest string
		out := cache.Output{Digest: &digest, Unpack: func(src io.Reader) error {
			_, err := io.Copy(dst, src)
			return err
		}}
		small, ok := (cache.Store{Dir: store.Dir}).GetOutput(s.leaf, &out)
		if !ok || digest != s.previous {
			return fmt.Errorf("analysis cache entry changed")
		}
		if small != nil {
			_, err := dst.Write(small)
			return err
		}
		return nil
	})
}

func (s *graphSlot) put(store cache.Store, g graph, data []byte) {
	if name, old, now := s.difference(g); name != "" && s.preserve(store, variantKey(s.base, name, old)) == nil {
		store.Put(variantKey(s.base, name, now), data)
		store.Put(s.leaf, append([]byte{1}, name...))
		return
	}
	store.Put(s.leaf, data)
}

func (a *analyzer) saveGraph(store cache.Store, key string, data []byte, lookup *graphLookup) {
	if len(a.watched) == 0 && len(a.graph.ExtensionFacts) == 0 && len(lookup.indexes) == 0 {
		lookup.inline.slot.put(store, a.graph, data)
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
	// When the first watched variant arrives, move the old plain record
	// aside. Its split keys stay rooted at the original analysis key.
	if lookup.inlineDigest != "" {
		root := graphSlot{leaf: key, previous: lookup.inlineDigest}
		if root.preserve(store, cache.Key("plain-graph", key)) == nil {
			lookup.indexes = append(lookup.indexes, graphIndex{})
		}
	}
	indexes := []graphIndex{index}
	slot := index.slotFor(key, a.watched)
	for _, prior := range lookup.indexes {
		if index.sameWatches(prior) {
			if prior.start == slot.leaf {
				slot = prior.slot
			}
		} else if len(indexes) < maxWatchSets {
			indexes = append(indexes, prior)
		}
	}
	raw, _ := json.Marshal(indexes)
	slot.put(store, a.graph, data)
	store.Put(key, append([]byte{0}, raw...))
}

func (index graphIndex) slotFor(key string, observed map[string]string) graphSlot {
	if len(observed) == 0 && len(index.Facts) == 0 {
		return graphSlot{base: key, leaf: cache.Key("plain-graph", key)}
	}
	key = cache.Key("watched-graph", []any{key, observed, index.Facts})
	return graphSlot{base: key, leaf: key}
}

// Overlapping watch sets often share a large lockfile. Hash it once and
// decode only when the digest shortcut fails for at least one candidate.
type graphReads struct {
	digests map[string]string
	lock    []byte
	facts   *lockFacts
}

func (r *graphReads) digest(name string) (string, bool) {
	if digest, ok := r.digests[name]; ok {
		return digest, true
	}
	var digest string
	if name == moduleLock {
		var err error
		r.lock, digest, err = readModuleLock()
		if err != nil {
			return "", false
		}
	} else {
		var ok bool
		if digest, ok = watchedDigest(name); !ok {
			return "", false
		}
	}
	if r.digests == nil {
		r.digests = make(map[string]string)
	}
	r.digests[name] = digest
	return digest, true
}

func (index *graphIndex) observe(r *graphReads) (map[string]string, bool) {
	if len(index.Facts) != 0 {
		digest, ok := r.digest(moduleLock)
		if !ok {
			return nil, false
		}
		if digest != index.LockDigest {
			if r.facts == nil {
				var err error
				if r.facts, err = parseLockFacts(r.lock); err != nil {
					return nil, false
				}
			}
			for name, input := range index.Facts {
				index.Facts.observe(r.facts, name, input.Version)
			}
			index.LockDigest = digest
		}
	}
	if len(index.Paths) == 0 {
		return nil, true
	}
	observed := make(map[string]string, len(index.Paths))
	for _, name := range index.Paths {
		digest, ok := r.digest(name)
		if !ok {
			return nil, false
		}
		observed[name] = digest
	}
	return observed, true
}

func (a *analyzer) cachedGraph(store cache.Store, key string, lookup *graphLookup) (graph, bool) {
	if a.progress != nil {
		defer a.progress.Activity("Checking analysis cache")()
	}
	lookup.inline.slot = graphSlot{base: key, leaf: key}
	data, ok := store.GetOutput(key, &cache.Output{Digest: &lookup.inline.slot.previous})
	if !ok || len(data) == 0 {
		return graph{}, false
	}
	if data[0] != 0 {
		lookup.inlineDigest = lookup.inline.slot.previous
		return a.matchGraph(store, &lookup.inline, data, nil)
	}
	var indexes []graphIndex
	if json.Unmarshal(data[1:], &indexes) != nil || len(indexes) > maxWatchSets {
		return graph{}, false
	}
	lookup.indexes = indexes
	var reads graphReads
	for i := range indexes {
		index := &indexes[i]
		observed, ok := index.observe(&reads)
		if !ok {
			continue
		}
		index.slot = index.slotFor(key, observed)
		index.start = index.slot.leaf
		if data, ok := store.GetOutput(index.slot.leaf, &cache.Output{Digest: &index.slot.previous}); ok {
			if g, hit := a.matchGraph(store, index, data, observed); hit {
				return g, true
			}
		}
	}
	return graph{}, false
}

func (a *analyzer) matchGraph(store cache.Store, index *graphIndex, data []byte, observed map[string]string) (graph, bool) {
	slot := &index.slot
	out := &cache.Output{Digest: &slot.previous}
	depth := 0
	for len(data) > 0 && data[0] == 1 {
		name := string(data[1:])
		if depth == maxGraphSplits {
			return graph{}, false
		}
		digest, valid := a.variantDigest(name)
		if !valid {
			return graph{}, false
		}
		if !strings.HasPrefix(name, "//") {
			if observed == nil {
				observed = make(map[string]string)
			}
			observed[name] = digest
		}
		slot.leaf = variantKey(slot.base, name, digest)
		slot.base = slot.leaf
		var ok bool
		data, ok = store.GetOutput(slot.leaf, out)
		if !ok {
			return graph{}, false
		}
		depth++
	}
	// A previous graph may have watched different paths. The index is
	// only a lookup hint; validate every dependency of the selected graph.
	g, ok := decodeGraph(data)
	if ok && maps.Equal(g.ExtensionFacts, index.Facts) {
		if a.matches(g, observed) {
			return g, true
		}
		if depth < maxGraphSplits {
			slot.packages, slot.modules = g.Packages, g.Modules
		}
	}
	return graph{}, false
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
	Genrules       *packedGenrules           `json:",omitempty"`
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
	Packed     *packedText `json:",omitempty"`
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
			r.RepoFiles = append(r.RepoFiles, rawRepoFile{Repo: repo, Name: name, Size: len(file.Data)})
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

// Keep each source independently recoverable: editing one action should
// not require expanding all the modules generated by Gazelle. Only pinned
// trees can use the recorded digest without materializing the repository.
const minPackedSource = 4 << 10

func (r *graphRecord) compressSources(g graph, jobs int) int {
	var writers sync.Pool
	writers.New = func() any {
		w, _ := flate.NewWriter(io.Discard, flate.BestSpeed)
		return w
	}
	parallelInputs(len(r.RepoFiles), min(jobs, 4), func(i int) error {
		entry := &r.RepoFiles[i]
		repo := g.Repositories[entry.Repo]
		if repo.PinnedTree == "" || entry.Size < minPackedSource || entry.Size > maxPackedText {
			return nil
		}
		data := repo.Generated[entry.Name].Data
		var buf bytes.Buffer
		w := writers.Get().(*flate.Writer)
		w.Reset(&buf)
		_, err := w.Write(data)
		closed := w.Close()
		writers.Put(w)
		if err == nil && closed == nil && buf.Len() <= len(data)*3/4 {
			entry.Packed = &packedText{Size: len(data), Digest: cache.Digest(data), data: buf.Bytes()}
			entry.Size = buf.Len()
		}
		return nil
	})
	total := 0
	for _, entry := range r.RepoFiles {
		total += entry.Size
	}
	return total
}

// Avoid quoting and parsing entire generated files as JSON. The cache
// checksum covers the metadata and the concatenated literal bytes together.
const largeLiteral = 16 << 10

// A large FileWrite also exists in the action cache. Keep a compact
// fallback in the graph so a hit needs neither a second full transfer
// nor a second hash of the text. Only inflate on an action miss.
type packedText struct {
	Size   int
	Digest string
	data   []byte
}

const maxPackedText = 64 << 20

func packText(content string) *packedText {
	if len(content) < cache.StreamThreshold || len(content) > maxPackedText {
		return nil
	}
	var buf bytes.Buffer
	w, _ := flate.NewWriter(&buf, flate.BestSpeed)
	// Avoid copying the entire string to feed the compressor. Stop early
	// for poorly compressible payloads rather than retaining two copies.
	var chunk [64 << 10]byte
	for rest := content; rest != ""; {
		n := copy(chunk[:], rest)
		if _, err := w.Write(chunk[:n]); err != nil || buf.Len() > len(content)/4 {
			return nil
		}
		rest = rest[n:]
	}
	if w.Close() != nil || buf.Len() > len(content)/4 {
		return nil
	}
	return &packedText{Size: len(content), Digest: cache.Digest([]byte(content)), data: buf.Bytes()}
}

func (p *packedText) unpack() ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(p.data))
	defer r.Close()
	// Leave room for ReadFrom's final EOF check without growing the buffer.
	out := bytes.NewBuffer(make([]byte, 0, p.Size+bytes.MinRead))
	n, err := out.ReadFrom(io.LimitReader(r, int64(p.Size)+1))
	if err != nil || n != int64(p.Size) || cache.Digest(out.Bytes()) != p.Digest {
		return nil, fmt.Errorf("corrupt packed graph payload")
	}
	return out.Bytes(), nil
}

func encodeGraph(g graph, jobs int) ([]byte, error) {
	record := graphRecord{graph: g}
	rawSize := record.packRepoFiles()
	if rawSize >= cache.StreamThreshold {
		rawSize = record.compressSources(g, jobs)
	}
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
			if len(a.Inputs) == 0 {
				text.Packed = packText(text.Content)
				if text.Packed != nil {
					size = len(text.Packed.data)
				}
			}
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
	actions := record.Actions
	genrules := record.packGenrules()
	rawSize += len(genrules)
	data, err := json.Marshal(record)
	if err != nil || rawSize == 0 {
		return data, err
	}
	data = append(slices.Grow(data, rawSize+1), 0)
	data = append(data, genrules...)
	for _, literal := range record.Literals {
		if packed := actions[literal[0]].Text.Packed; packed != nil {
			data = append(data, packed.data...)
		} else {
			data = append(data, g.Actions[literal[0]].Text.Content...)
		}
	}
	for _, file := range record.RepoFiles {
		if file.Packed != nil {
			data = append(data, file.Packed.data...)
		} else {
			data = append(data, g.Repositories[file.Repo].Generated[file.Name].Data...)
		}
	}
	return data, nil
}

func decodeGraph(data []byte) (graph, bool) {
	var record graphRecord
	metadata, raw, _ := bytes.Cut(data, []byte{0})
	if json.Unmarshal(metadata, &record) != nil {
		return graph{}, false
	}
	if p := record.Genrules; p != nil {
		if p.Size <= 0 || p.Size > len(raw) || !record.unpackGenrules(raw[:p.Size]) {
			return graph{}, false
		}
		raw = raw[p.Size:]
	}
	if len(record.ArchiveMembers) != 0 && !record.unpackArchiveMembers() {
		return graph{}, false
	}
	prev := -1
	for _, literal := range record.Literals {
		i, n := literal[0], literal[1]
		if i <= prev || i >= len(record.Actions) || record.Actions[i].Text == nil || n <= 0 || n > len(raw) {
			return graph{}, false
		}
		text := record.Actions[i].Text
		if p := text.Packed; p != nil {
			if p.Size < cache.StreamThreshold || p.Size > maxPackedText || n > p.Size/4 || len(p.Digest) != 2*sha256.Size {
				return graph{}, false
			}
			p.data = raw[:n:n]
		} else if n >= largeLiteral {
			text.Content = string(raw[:n])
		} else {
			return graph{}, false
		}
		raw, prev = raw[n:], i
	}
	for _, entry := range record.RepoFiles {
		repo := record.Repositories[entry.Repo]
		if repo == nil || entry.Size <= 0 || entry.Size > len(raw) {
			return graph{}, false
		}
		file, ok := repo.Generated[entry.Name]
		if !ok || file.Data != nil || file.packed != nil {
			return graph{}, false
		}
		payload := raw[:entry.Size:entry.Size]
		if p := entry.Packed; p != nil {
			if repo.PinnedTree == "" || p.Size < minPackedSource || p.Size > maxPackedText ||
				entry.Size > p.Size*3/4 || len(p.Digest) != 2*sha256.Size {
				return graph{}, false
			}
			p.data, file.packed = payload, p
		} else if entry.Size >= rawRepoThreshold {
			file.Data = payload
		} else {
			return graph{}, false
		}
		raw = raw[entry.Size:]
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
		if text := a.Text; text != nil && text.Packed != nil {
			if text.Packed.data == nil || len(a.Inputs) != 0 || text.Content != "" || text.Manifest != nil || text.Args != nil {
				return graph{}, false
			}
		}
		if a.Run != nil && a.Run.UnusedInputs != nil && a.validateUnusedInputs() != nil {
			return graph{}, false
		}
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
