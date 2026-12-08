// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	_ "image/gif" // decoders of the thumbnails: Go code only
	"image/jpeg"
	_ "image/png"
	"io"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/registry"
)

// Thumbnails: Go decoders only, in the child, nothing kept on the host.

// MaxThumbnails is how many fs.thumbnail children run at once. A folder of pictures asks for a hundred of them
// together, and each decodes a whole picture: the others wait their turn and leave with their request.
const MaxThumbnails = 3

// inTurn runs at most cap(slots) calls of h at once. A call that waits is checked (account, mount, guard) only
// when its turn comes, so what it is allowed is what holds then.
func inTurn(h registry.BinaryHandler, slots chan struct{}) registry.BinaryHandler {
	return func(ctx context.Context, raw json.RawMessage, body io.Reader, open func(any) (io.Writer, error)) (any, error) {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return nil, apierr.New(apierr.Busy, "the request ended before its turn")
		}
		defer func() { <-slots }()
		return h(ctx, raw, body, open)
	}
}

// thumbnail decodes a raster image with the Go decoders and replies a JPEG at most size pixels wide or high. A
// JPEG that carries a preview of its own large enough for the size asked (most cameras and phones write one) is
// answered from it, without decoding the picture.
func (x *child) thumbnail(p params, open func(any) (io.Writer, error)) error {
	f, fi, err := x.openFile(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi.Size() > maxImage {
		return bad("image too large for a thumbnail")
	}
	cfg, format, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxPixels {
		return bad("not an image the thumbnailer reads")
	}
	size := p.Size
	if size <= 0 {
		size = 256
	}
	var img image.Image
	if format == "jpeg" && (cfg.Width > size || cfg.Height > size) {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		img = embeddedPreview(f, cfg.Width, cfg.Height, size)
	}
	if img == nil {
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if img, _, err = image.Decode(f); err != nil {
			return bad("not an image the thumbnailer reads")
		}
	}
	thumb := scale(img, size)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, thumb, &jpeg.Options{Quality: 80}); err != nil {
		return err
	}
	b := thumb.Bounds()
	w, err := open(map[string]any{"type": "image/jpeg", "width": b.Dx(), "height": b.Dy(), "size": buf.Len()})
	if err != nil {
		return err
	}
	_, err = w.Write(buf.Bytes())
	return err
}

// ---- the preview a JPEG carries (Exif, the second image directory) ----

const (
	// exifScan is how far into the file the Exif segment is looked for (it is the first or second segment),
	// exifSegments how many segments are passed over on the way.
	exifScan     = 1 << 20
	exifSegments = 32
	// previewSide is the largest side of a preview that is decoded. A preview is at most one segment (64 KiB), so
	// a larger one is a lie.
	previewSide = 2048
)

// embeddedPreview returns the preview stored in the JPEG read from r when it can stand in for the picture
// (width × height) at the size asked: at least as large as the size on its longer side and of the same shape
// (cameras store a 160×120 preview with black bands for a 3:2 picture; an edited picture may keep the preview of
// the original). Anything wrong in the file gives nil, and the picture itself is decoded.
func embeddedPreview(r io.Reader, width, height, size int) image.Image {
	data := exifPreview(exifSegment(io.LimitReader(r, exifScan)))
	if data == nil {
		return nil
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > previewSide || cfg.Height > previewSide {
		return nil
	}
	if max(cfg.Width, cfg.Height) < size || !sameShape(cfg.Width, cfg.Height, width, height) {
		return nil
	}
	img, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return img
}

// sameShape reports whether w×h has the proportions of W×H, within a pixel and 2 %.
func sameShape(w, h, W, H int) bool {
	d := int64(h)*int64(W) - int64(w)*int64(H)
	if d < 0 {
		d = -d
	}
	return d*50 <= 50*int64(W)+int64(w)*int64(H)
}

// exifSegment returns the TIFF data of the Exif segment of a JPEG, nil when there is none before the picture
// data or the file is not what it says.
func exifSegment(r io.Reader) []byte {
	br := bufio.NewReader(r)
	var head [4]byte
	if _, err := io.ReadFull(br, head[:2]); err != nil || head[0] != 0xFF || head[1] != 0xD8 {
		return nil
	}
	for range exifSegments {
		if _, err := io.ReadFull(br, head[:]); err != nil || head[0] != 0xFF {
			return nil
		}
		marker, n := head[1], int(head[2])<<8|int(head[3])
		if n < 2 || marker == 0xDA || marker == 0xD9 { // the picture data, or the end
			return nil
		}
		n -= 2
		if marker != 0xE1 {
			if _, err := br.Discard(n); err != nil {
				return nil
			}
			continue
		}
		seg := make([]byte, n) // at most 64 KiB
		if _, err := io.ReadFull(br, seg); err != nil {
			return nil
		}
		if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
			return seg[6:]
		}
		// another APP1 (XMP): go on
	}
	return nil
}

// exifPreview returns the JPEG the second image directory of the TIFF data points to, nil when there is none.
// Every offset and length comes from the file: each is checked against the data before it is used.
func exifPreview(t []byte) []byte {
	if len(t) < 8 {
		return nil
	}
	var bo binary.ByteOrder
	switch string(t[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return nil
	}
	if bo.Uint16(t[2:]) != 42 {
		return nil
	}
	_, second, ok := tiffDirectory(t, bo, bo.Uint32(t[4:]))
	if !ok || second == 0 {
		return nil
	}
	entries, _, ok := tiffDirectory(t, bo, second)
	if !ok {
		return nil
	}
	var offset, length uint64
	for ; len(entries) >= 12; entries = entries[12:] {
		e := entries[:12]
		var v uint64
		switch typ, count := bo.Uint16(e[2:]), bo.Uint32(e[4:]); {
		case typ == 3 && count == 1: // SHORT
			v = uint64(bo.Uint16(e[8:]))
		case typ == 4 && count == 1: // LONG
			v = uint64(bo.Uint32(e[8:]))
		default:
			continue
		}
		switch bo.Uint16(e) {
		case 0x0103: // Compression: 6 is JPEG
			if v != 6 {
				return nil
			}
		case 0x0201: // JPEGInterchangeFormat
			offset = v
		case 0x0202: // JPEGInterchangeFormatLength
			length = v
		}
	}
	if offset < 8 || length < 4 || offset+length > uint64(len(t)) {
		return nil
	}
	data := t[offset : offset+length]
	if data[0] != 0xFF || data[1] != 0xD8 {
		return nil
	}
	return data
}

// tiffDirectory returns the entries (12 bytes each) of the image directory at off and the offset of the next
// directory (0: none).
func tiffDirectory(t []byte, bo binary.ByteOrder, off uint32) (entries []byte, next uint32, ok bool) {
	o := uint64(off)
	if o < 8 || o+2 > uint64(len(t)) {
		return nil, 0, false
	}
	end := o + 2 + uint64(bo.Uint16(t[o:]))*12
	if end > uint64(len(t)) {
		return nil, 0, false
	}
	if end+4 <= uint64(len(t)) {
		next = bo.Uint32(t[end:])
	}
	return t[o+2 : end], next, true
}

// ---- scaling ----

// scale fits img in size×size by sampling the nearest pixel: enough for a thumbnail, no dependency. The kinds of
// image the decoders give are read straight from their pixel arrays; any other kind goes through its At method,
// with the same result.
func scale(img image.Image, size int) image.Image {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= size && h <= size {
		return img
	}
	nw, nh := size, h*size/w
	if h > w {
		nw, nh = w*size/h, size
	}
	nw, nh = max(nw, 1), max(nh, 1)
	out := image.NewRGBA(image.Rect(0, 0, nw, nh))
	xs := make([]int, nw) // the source column of every column
	for i := range xs {
		xs[i] = b.Min.X + i*w/nw
	}
	var palette [][4]uint8
	if src, ok := img.(*image.Paletted); ok {
		palette = make([][4]uint8, len(src.Palette))
		for i, c := range src.Palette {
			p := color.RGBAModel.Convert(c).(color.RGBA)
			palette[i] = [4]uint8{p.R, p.G, p.B, p.A}
		}
	}
	for y := range nh {
		sy := b.Min.Y + y*h/nh
		row := out.Pix[y*out.Stride : y*out.Stride+4*nw]
		switch src := img.(type) {
		case *image.YCbCr:
			for i, sx := range xs {
				ci := src.COffset(sx, sy)
				r, g, bl := color.YCbCrToRGB(src.Y[src.YOffset(sx, sy)], src.Cb[ci], src.Cr[ci])
				row[4*i], row[4*i+1], row[4*i+2], row[4*i+3] = r, g, bl, 0xff
			}
		case *image.Gray:
			for i, sx := range xs {
				v := src.Pix[src.PixOffset(sx, sy)]
				row[4*i], row[4*i+1], row[4*i+2], row[4*i+3] = v, v, v, 0xff
			}
		case *image.RGBA:
			for i, sx := range xs {
				o := src.PixOffset(sx, sy)
				copy(row[4*i:4*i+4], src.Pix[o:o+4])
			}
		case *image.NRGBA:
			for i, sx := range xs {
				o := src.PixOffset(sx, sy)
				p := src.Pix[o : o+4 : o+4]
				switch a := uint32(p[3]); a {
				case 0xff:
					copy(row[4*i:4*i+4], p)
				case 0:
					// transparent: left zero
				default: // as color.NRGBA.RGBA does it
					row[4*i] = uint8(uint32(p[0]) * 0x101 * a / 0xff >> 8)
					row[4*i+1] = uint8(uint32(p[1]) * 0x101 * a / 0xff >> 8)
					row[4*i+2] = uint8(uint32(p[2]) * 0x101 * a / 0xff >> 8)
					row[4*i+3] = p[3]
				}
			}
		case *image.Paletted:
			for i, sx := range xs {
				if c := int(src.Pix[src.PixOffset(sx, sy)]); c < len(palette) {
					copy(row[4*i:4*i+4], palette[c][:])
				}
			}
		default:
			for i, sx := range xs {
				out.Set(i, y, img.At(sx, sy))
			}
		}
	}
	return out
}
