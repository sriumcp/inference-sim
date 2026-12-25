package cubin

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

// WheelResult is every cubin and PTX entry of one wheel, with the wheel's sha256.
type WheelResult struct {
	SHA256 string
	Images []Image
	PTX    []PTXEntry
	// Members are the wheel members that held at least one cubin or PTX entry, sorted.
	Members []string
}

// maxMember bounds one wheel member read into memory (the largest, libcublasLt, is under 1 GiB).
const maxMember = 2 << 30

// ReadWheel opens a wheel (a zip) and reads every member that is an ELF: bare cubins and host
// objects carrying fatbins. Nothing is extracted to disk and nothing is executed.
func ReadWheel(path string, wantSM func(uint32) bool) (WheelResult, error) {
	var res WheelResult
	f, err := os.Open(path)
	if err != nil {
		return res, err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return res, err
	}
	res.SHA256 = hex.EncodeToString(h.Sum(nil))
	st, err := f.Stat()
	if err != nil {
		return res, err
	}
	z, err := zip.NewReader(f, st.Size())
	if err != nil {
		return res, fmt.Errorf("%s: %w", path, err)
	}
	names := map[string]bool{}
	for _, m := range z.File {
		if m.FileInfo().IsDir() || m.UncompressedSize64 < 64 || m.UncompressedSize64 > maxMember {
			continue
		}
		if !strings.HasSuffix(m.Name, ".so") && !strings.Contains(m.Name, ".so.") && !strings.HasSuffix(m.Name, ".cubin") {
			continue
		}
		rc, err := m.Open()
		if err != nil {
			return res, err
		}
		b, err := io.ReadAll(io.LimitReader(rc, maxMember))
		_ = rc.Close() // read only; a bad checksum is ReadAll's error
		if err != nil {
			return res, fmt.Errorf("%s: %w", m.Name, err)
		}
		imgs, ptx, ok, err := ReadFile(m.Name, bytes.NewReader(b), int64(len(b)), wantSM)
		if err != nil {
			return res, err
		}
		if ok && (len(imgs) > 0 || len(ptx) > 0) {
			names[m.Name] = true
		}
		res.Images = append(res.Images, imgs...)
		res.PTX = append(res.PTX, ptx...)
	}
	for n := range names {
		res.Members = append(res.Members, n)
	}
	sort.Strings(res.Members)
	return res, nil
}
