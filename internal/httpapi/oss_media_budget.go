package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"time"

	"golang.org/x/sync/semaphore"
)

// One process-wide budget shared by HTTP and import workers. Charge actual
// dimensions at the decoder and separately reserve buffered inputs per pipeline.
const mediaBytes int64 = 512 << 20

var mediaWorkingSet = semaphore.NewWeighted(mediaBytes)
var errMediaBudget = errors.New("media working set exceeds processing budget")

func reserveMedia(ctx context.Context, n int64) (func(), error) {
	if n <= 0 || n > mediaBytes {
		return nil, errMediaBudget
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := mediaWorkingSet.Acquire(wait, n); err != nil {
		return nil, err
	}
	return func() { mediaWorkingSet.Release(n) }, nil
}
func reserveRaster(ctx context.Context, w, h int, frames int64) (func(), error) {
	if w <= 0 || h <= 0 || w > 8192 || h > 8192 || int64(w)*int64(h) > maxValidatedRasterPixels || frames < 0 || frames > maxValidatedGIFTotalPixels {
		return nil, errMediaBudget
	}
	return reserveMedia(ctx, 16<<20+int64(w)*int64(h)*20+frames*2)
}

// Bound the real directory walk as well as the untrusted EOCD count before
// archive/zip can allocate File structs or extra fields. Reject multi-disk,
// disguised records, offsets into other members and prepended executables.
func boundedZIP(ctx context.Context, r io.ReaderAt, n int64, limit int) (*zip.Reader, error) {
	bad := errors.New("invalid or excessive ZIP directory")
	if n < 22 || limit < 1 || ctx.Err() != nil {
		return nil, bad
	}
	tail := make([]byte, min(n, 65557))
	if _, err := r.ReadAt(tail, n-int64(len(tail))); err != nil {
		return nil, err
	}
	i := bytes.LastIndex(tail, []byte("PK\x05\x06"))
	if i < 0 || len(tail)-i < 22 {
		return nil, bad
	}
	e := tail[i:]
	le := binary.LittleEndian
	if int(le.Uint16(e[20:])) != len(e)-22 || le.Uint32(e[4:]) != 0 || le.Uint16(e[8:]) != le.Uint16(e[10:]) {
		return nil, bad
	}
	count, size, off, end := int64(le.Uint16(e[10:])), int64(le.Uint32(e[12:])), int64(le.Uint32(e[16:])), n-int64(len(e))
	if count == 65535 && limit >= 65535 {
		var z [76]byte
		if _, err := r.ReadAt(z[:], end-76); err != nil || le.Uint32(z[:]) != 0x06064b50 || le.Uint64(z[4:]) != 44 || le.Uint32(z[56:]) != 0x07064b50 || le.Uint64(z[64:]) != uint64(end-76) || le.Uint64(z[16:]) != 0 || le.Uint64(z[24:]) != le.Uint64(z[32:]) {
			return nil, bad
		}
		count, size, off, end = int64(le.Uint64(z[32:])), int64(le.Uint64(z[40:])), int64(le.Uint64(z[48:])), end-76
	}
	if count < 1 || count > int64(limit) || size < 46*count || size > min(int64(limit)*2048, 32<<20) || off < 0 || off != end-size {
		return nil, bad
	}
	dir := make([]byte, size)
	if _, err := r.ReadAt(dir, off); err != nil {
		return nil, err
	}
	for j := int64(0); j < count; j++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if len(dir) < 46 || le.Uint32(dir) != 0x02014b50 || le.Uint16(dir[8:])&1 != 0 || int64(le.Uint32(dir[42:])) >= off {
			return nil, bad
		}
		name, extra, comment := int(le.Uint16(dir[28:])), int(le.Uint16(dir[30:])), int(le.Uint16(dir[32:]))
		record := 46 + name + extra + comment
		if name == 0 || name > 1024 || extra > 4096 || comment > 1024 || record > len(dir) {
			return nil, bad
		}
		dir = dir[record:]
	}
	if len(dir) > 0 {
		return nil, bad
	}
	a, err := zip.NewReader(r, n)
	if err != nil || int64(len(a.File)) != count {
		return nil, bad
	}
	return a, nil
}

// Validate the JPEG marker stream independently of the decoder's read-ahead.
func exactJPEG(data []byte) bool {
	if len(data) < 4 || data[0] != 255 || data[1] != 216 {
		return false
	}
	scan := false
	for i := 2; i < len(data); {
		if data[i] != 255 {
			if !scan {
				return false
			}
			i++
			continue
		}
		for i < len(data) && data[i] == 255 {
			i++
		}
		if i == len(data) {
			return false
		}
		m := data[i]
		i++
		if m == 217 {
			return i == len(data)
		}
		if scan && (m == 0 || m >= 208 && m <= 215) {
			continue
		}
		if m == 0 || m == 216 || i+2 > len(data) {
			return false
		}
		k := int(binary.BigEndian.Uint16(data[i:]))
		if k < 2 || k > len(data)-i {
			return false
		}
		scan = m == 218
		i += k
	}
	return false
}

// Check document complexity before allocating a generic tree for projection.
func boundedExportJSON(raw []byte) bool {
	if len(raw) > 16<<20 || !json.Valid(raw) {
		return false
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	depth := 0
	for count := 0; count < 250000; count++ {
		v, err := d.Token()
		if err == io.EOF {
			return depth == 0 && count > 0
		}
		if err != nil {
			return false
		}
		switch x := v.(type) {
		case json.Delim:
			if x == '[' || x == '{' {
				depth++
			} else {
				depth--
			}
			if depth > 24 {
				return false
			}
		case string:
			if len(x) > 1<<20 {
				return false
			}
		case json.Number:
			if len(x) > 128 {
				return false
			}
		}
	}
	return false
}
