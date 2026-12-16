package build

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Debian packages use the short-name, flat subset of ar. Keep the inner
// control and data tarballs compressed: upstream rules consume their exact
// bytes, including the compression format chosen by the distribution.
func (s *archiveSource) extractDeb(stream io.Reader, dir string) error {
	var header [60]byte
	if _, err := io.ReadFull(stream, header[:8]); err != nil || string(header[:8]) != "!<arch>\n" {
		return fmt.Errorf("invalid Debian archive %s", s.File)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	buf := make([]byte, 64<<10)
	files := 0
	for {
		if _, err := io.ReadFull(stream, header[:]); err == io.EOF {
			break
		} else if err != nil {
			return err
		}
		raw := strings.TrimSuffix(strings.TrimRight(string(header[:16]), " "), "/")
		size, sizeErr := strconv.ParseUint(strings.TrimSpace(string(header[48:58])), 10, 63)
		mode, modeErr := strconv.ParseUint(strings.TrimSpace(string(header[40:48])), 8, 32)
		if string(header[58:]) != "`\n" || sizeErr != nil || modeErr != nil || strings.Contains(raw, "/") || !validPath(raw) {
			return fmt.Errorf("invalid ar member %q in %s", raw, s.File)
		}
		name, err := s.member(raw)
		if err != nil {
			return err
		}
		data := &io.LimitedReader{R: stream, N: int64(size)}
		if name == "" {
			_, err = io.Copy(io.Discard, data)
		} else {
			err = writeMember(root, name, os.FileMode(mode), data, buf)
			files++
		}
		if err != nil {
			return err
		}
		if data.N != 0 {
			return io.ErrUnexpectedEOF
		}
		if size%2 != 0 {
			if _, err := io.ReadFull(stream, header[:1]); err != nil || header[0] != '\n' {
				return fmt.Errorf("invalid ar padding after %q", raw)
			}
		}
	}
	if files == 0 {
		return fmt.Errorf("%s: no files for strip_prefix %q", s.File, s.Prefix)
	}
	return nil
}
