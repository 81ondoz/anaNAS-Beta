// SPDX-License-Identifier: AGPL-3.0-only

package fs

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/81ondoz/ananas/agent/internal/apierr"
	"github.com/81ondoz/ananas/agent/internal/optest"
	"github.com/81ondoz/ananas/agent/internal/sysexec"
	"github.com/81ondoz/ananas/agent/internal/validate"
)

var (
	red  = color.RGBA{255, 0, 0, 255}
	blue = color.RGBA{0, 0, 255, 255}
)

// solidJPEG is a JPEG of one colour.
func solidJPEG(t testing.TB, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		copy(img.Pix[i:], []byte{c.R, c.G, c.B, c.A})
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 60}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Where the parts of the TIFF data made by exifWith are.
const (
	tiffSecond   = 4  // the offset of the first directory (an empty one at 8, which names the second at 14)
	tiffCount    = 14 // the number of entries of the second directory
	tiffCompress = 24 // the value of its entries: compression, offset and length of the preview
	tiffOffset   = 36
	tiffLength   = 48
	tiffPreview  = 56 // the preview itself
)

// exifWith is the TIFF data of an Exif segment whose second directory points to preview.
func exifWith(bo binary.ByteOrder, preview []byte) []byte {
	t := make([]byte, tiffPreview, tiffPreview+len(preview))
	copy(t, "II")
	if bo == binary.BigEndian {
		copy(t, "MM")
	}
	bo.PutUint16(t[2:], 42)
	bo.PutUint32(t[tiffSecond:], 8)
	bo.PutUint16(t[8:], 0)   // no entry in the first directory
	bo.PutUint32(t[10:], 14) // the second directory
	bo.PutUint16(t[tiffCount:], 3)
	entry := func(at int, tag, typ uint16, value uint32) {
		bo.PutUint16(t[at:], tag)
		bo.PutUint16(t[at+2:], typ)
		bo.PutUint32(t[at+4:], 1)
		if typ == 3 {
			bo.PutUint16(t[at+8:], uint16(value))
		} else {
			bo.PutUint32(t[at+8:], value)
		}
	}
	entry(16, 0x0103, 3, 6)
	entry(28, 0x0201, 4, tiffPreview)
	entry(40, 0x0202, 4, uint32(len(preview)))
	return append(t, preview...)
}

// withExif puts the TIFF data in an Exif segment right after the start of the JPEG, as a camera does, behind an
// XMP segment with the same marker.
func withExif(picture, tiff []byte) []byte {
	segment := func(payload []byte) []byte {
		return append([]byte{0xFF, 0xE1, byte((len(payload) + 2) >> 8), byte(len(payload) + 2)}, payload...)
	}
	out := append([]byte{}, picture[:2]...)
	out = append(out, segment([]byte("http://ns.adobe.com/xap/1.0/\x00<x/>"))...)
	out = append(out, segment(append([]byte("Exif\x00\x00"), tiff...))...)
	return append(out, picture[2:]...)
}

// thumbnailOf writes data as a file of the share and asks for its thumbnail.
func thumbnailOf(t *testing.T, root string, data []byte, size int) (image.Image, error) {
	t.Helper()
	must(t, os.WriteFile(filepath.Join(root, "p.jpg"), data, 0o644))
	_, out, err := call(root, "fs.thumbnail", map[string]any{"path": "p.jpg", "size": size}, nil)
	if err != nil {
		return nil, err
	}
	img, format, err := image.Decode(bytes.NewReader(out))
	if err != nil || format != "jpeg" {
		t.Fatalf("the answer is not a JPEG: %s %v", format, err)
	}
	return img, nil
}

// colourOf says which of the two test colours the middle of img has.
func colourOf(img image.Image) string {
	b := img.Bounds()
	r, _, bl, _ := img.At(b.Min.X+b.Dx()/2, b.Min.Y+b.Dy()/2).RGBA()
	switch {
	case r > 0xC000 && bl < 0x4000:
		return "red"
	case bl > 0xC000 && r < 0x4000:
		return "blue"
	}
	return "other"
}

// A JPEG with a preview of its own is answered from the preview when that is large enough for the size asked,
// and from the picture when it is not.
func TestThumbnailFromThePreviewOfAJPEG(t *testing.T) {
	root, _ := share(t)
	picture, preview := solidJPEG(t, 1600, 1200, blue), solidJPEG(t, 320, 240, red)
	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		data := withExif(picture, exifWith(bo, preview))
		for _, c := range []struct {
			size, w, h int
			from       string
		}{{128, 128, 96, "red"}, {256, 256, 192, "red"}, {320, 320, 240, "red"}, {512, 512, 384, "blue"}} {
			img, err := thumbnailOf(t, root, data, c.size)
			must(t, err)
			if b := img.Bounds(); b.Dx() != c.w || b.Dy() != c.h || colourOf(img) != c.from {
				t.Errorf("%v, size %d: %v from the %s one, want %d×%d from the %s one", bo, c.size, b, colourOf(img), c.w, c.h, c.from)
			}
		}
	}
	// A picture without a preview, and one small enough to need none.
	if img, err := thumbnailOf(t, root, picture, 128); err != nil || colourOf(img) != "blue" || img.Bounds().Dx() != 128 {
		t.Errorf("no preview: %v %v", img, err)
	}
	small := withExif(solidJPEG(t, 100, 80, blue), exifWith(binary.LittleEndian, preview))
	if img, err := thumbnailOf(t, root, small, 128); err != nil || colourOf(img) != "blue" || img.Bounds().Dx() != 100 {
		t.Errorf("a small picture: %v %v", img, err)
	}
}

// A preview of another shape is not the picture: cameras store 160×120 with black bands for a 3:2 picture, and an
// edited (cropped, turned) picture may keep the preview of the original.
func TestThumbnailIgnoresAPreviewOfAnotherShape(t *testing.T) {
	root, _ := share(t)
	for name, c := range map[string]struct{ w, h, pw, ph int }{
		"bands": {1500, 1000, 160, 120}, "turned": {1200, 1600, 320, 240}, "cropped": {1600, 600, 320, 240},
	} {
		data := withExif(solidJPEG(t, c.w, c.h, blue), exifWith(binary.LittleEndian, solidJPEG(t, c.pw, c.ph, red)))
		if img, err := thumbnailOf(t, root, data, 128); err != nil || colourOf(img) != "blue" {
			t.Errorf("%s: %v %v", name, img, err)
		}
	}
	for _, c := range [][4]int{{160, 120, 4000, 3000}, {160, 120, 4032, 3024}, {160, 107, 6000, 4000}, {120, 160, 3024, 4032}} {
		if !sameShape(c[0], c[1], c[2], c[3]) {
			t.Errorf("%v: a preview of the picture's shape was refused", c)
		}
	}
	for _, c := range [][4]int{{160, 120, 6000, 4000}, {160, 120, 3000, 4000}, {160, 160, 4000, 3000}, {1, 2048, 4000, 3000}} {
		if sameShape(c[0], c[1], c[2], c[3]) {
			t.Errorf("%v: a preview of another shape was taken", c)
		}
	}
}

// hugeJPEG is a small JPEG whose header says 65535×65535.
func hugeJPEG(t testing.TB) []byte {
	data := solidJPEG(t, 320, 240, red)
	at := bytes.Index(data, []byte{0xFF, 0xC0})
	if at < 0 {
		t.Fatal("no frame header")
	}
	copy(data[at+5:], []byte{0xFF, 0xFF, 0xFF, 0xFF}) // height, width
	return data
}

// Everything the Exif data says comes from the file. Whatever is wrong with it, the answer is the thumbnail of
// the picture itself: no crash, no read outside the segment, no large allocation.
func TestThumbnailWithAHostilePreview(t *testing.T) {
	root, _ := share(t)
	picture, preview := solidJPEG(t, 1600, 1200, blue), solidJPEG(t, 320, 240, red)
	le := binary.LittleEndian
	patch := func(at int, value uint32) []byte {
		tiff := exifWith(le, preview)
		le.PutUint32(tiff[at:], value)
		return tiff
	}
	patch16 := func(at int, value uint16) []byte {
		tiff := exifWith(le, preview)
		le.PutUint16(tiff[at:], value)
		return tiff
	}
	whole := exifWith(le, preview)
	cases := map[string][]byte{
		"offset past the data":             patch(tiffOffset, 0xFFFFFFF0),
		"offset and length that wrap":      patch(tiffOffset, 0xFFFFFFFF),
		"offset at the end":                patch(tiffOffset, uint32(len(whole))),
		"offset inside the header":         patch(tiffOffset, 4),
		"offset into the directory":        patch(tiffOffset, tiffCount),
		"length past the data":             patch(tiffLength, uint32(len(preview))+1),
		"length of four billion":           patch(tiffLength, 0xFFFFFFFF),
		"length zero":                      patch(tiffLength, 0),
		"length that cuts the preview":     patch(tiffLength, uint32(len(preview))/2),
		"no second directory":              patch(10, 0),
		"second directory past the data":   patch(10, 0xFFFFFFF0),
		"second directory is the first":    patch(10, 8),
		"second directory in the header":   patch(10, 2),
		"first directory past the data":    patch(tiffSecond, uint32(len(whole))-1),
		"first directory in the header":    patch(tiffSecond, 0),
		"65535 entries":                    patch16(tiffCount, 0xFFFF),
		"more entries than the data holds": patch16(tiffCount, uint16(len(whole)/12)),
		"not compressed as JPEG":           patch16(tiffCompress, 1),
		"not the TIFF number":              patch16(2, 43),
		"no byte order":                    append([]byte("XX"), whole[2:]...),
		"only the byte order":              whole[:2],
		"cut in the header":                whole[:7],
		"cut in the first directory":       whole[:11],
		"cut in the second directory":      whole[:30],
		"cut in the preview":               whole[:tiffPreview+len(preview)/3],
		"empty":                            {},
		"a preview that is not a JPEG":     exifWith(le, bytes.Repeat([]byte{0xFF, 0xD8, 0x00}, 300)),
		"a preview that is text":           exifWith(le, bytes.Repeat([]byte("preview "), 300)),
		"a preview of 65535×65535":         exifWith(le, hugeJPEG(t)),
		"a preview that is a PNG":          exifWith(le, pngOf(image.NewRGBA(image.Rect(0, 0, 320, 240)))),
		"a preview larger than is decoded": exifWith(le, solidJPEG(t, previewSide+16, (previewSide+16)*3/4, red)),
	}
	for name, tiff := range cases {
		if len(tiff) > 0xFFF0 {
			t.Fatalf("%s: the test data does not fit a segment", name)
		}
		img, err := thumbnailOf(t, root, withExif(picture, tiff), 128)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if b := img.Bounds(); colourOf(img) != "blue" || b.Dx() != 128 || b.Dy() != 96 {
			t.Errorf("%s: %v from the %s one", name, b, colourOf(img))
		}
	}

	// A file that ends inside its Exif segment, or whose segments lie about their length, is no picture at all.
	whole = withExif(picture, exifWith(le, preview))
	for name, data := range map[string][]byte{
		"ends in the segment":        whole[:60],
		"ends in the preview":        whole[:len(whole)-len(picture)-100],
		"a segment longer than file": append(append([]byte{}, whole[:2]...), 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x', 'i', 'f', 0, 0, 'I', 'I'),
		"a segment of length zero":   append(append([]byte{}, whole[:2]...), 0xFF, 0xE1, 0x00, 0x00, 0xFF, 0xD9),
	} {
		if _, err := thumbnailOf(t, root, data, 128); code(err) != apierr.InvalidParams {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func pngOf(img image.Image) []byte {
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

// The Exif reader never reads outside what it is given, whatever a byte says: every cut and every changed byte of
// a valid segment, then noise.
func TestExifPreviewNeverPanics(t *testing.T) {
	preview := solidJPEG(t, 64, 48, red)
	for _, bo := range []binary.ByteOrder{binary.LittleEndian, binary.BigEndian} {
		whole := exifWith(bo, preview)
		if got := exifPreview(whole); !bytes.Equal(got, preview) {
			t.Fatalf("%v: the preview of valid data: %d bytes", bo, len(got))
		}
		for n := 0; n <= len(whole); n++ {
			exifPreview(whole[:n])
		}
		for at := 0; at < tiffPreview+4; at++ {
			for _, v := range []byte{0x00, 0x01, 0x7F, 0x80, 0xFF} {
				changed := append([]byte{}, whole...)
				changed[at] = v
				if got := exifPreview(changed); got != nil && (len(got) < 4 || got[0] != 0xFF || got[1] != 0xD8) {
					t.Fatalf("byte %d = %#x: a preview that does not start as a JPEG", at, v)
				}
				embeddedPreview(bytes.NewReader(withExif(solidJPEG(t, 8, 8, blue), changed)), 1600, 1200, 64)
			}
		}
	}
	rng := rand.New(rand.NewSource(1))
	noise := make([]byte, 4096)
	for i := 0; i < 20000; i++ {
		n := rng.Intn(len(noise))
		rng.Read(noise[:n])
		if n >= 8 && i%2 == 0 { // half of them get past the header
			copy(noise, "II*\x00\x08\x00\x00\x00")
		}
		exifPreview(noise[:n])
		exifSegment(bytes.NewReader(append([]byte{0xFF, 0xD8}, noise[:n]...)))
	}
}

func FuzzExifPreview(f *testing.F) {
	preview := solidJPEG(f, 64, 48, red)
	f.Add(exifWith(binary.LittleEndian, preview))
	f.Add(exifWith(binary.BigEndian, preview))
	f.Add([]byte("II*\x00\x08\x00\x00\x00\xff\xff"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if got := exifPreview(data); got != nil && len(got) < 4 {
			t.Fatalf("a preview of %d bytes", len(got))
		}
		embeddedPreview(bytes.NewReader(withExif([]byte{0xFF, 0xD8, 0xFF, 0xD9}, data[:min(len(data), 0xFFF0)])), 1600, 1200, 64)
	})
}

// anyImage hides the kind of an image, so that scale reads it through At.
type anyImage struct{ image.Image }

// The pixel arrays are read with the result At gives, for every kind of image the decoders make, whole and as a
// part of a larger image.
func TestScaleReadsEveryKindAsAtDoes(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	fill := func(p []uint8) { rng.Read(p) }
	r := image.Rect(0, 0, 301, 203)
	images := map[string]image.Image{}
	for name, ratio := range map[string]image.YCbCrSubsampleRatio{"444": image.YCbCrSubsampleRatio444, "422": image.YCbCrSubsampleRatio422,
		"420": image.YCbCrSubsampleRatio420, "440": image.YCbCrSubsampleRatio440, "411": image.YCbCrSubsampleRatio411, "410": image.YCbCrSubsampleRatio410} {
		img := image.NewYCbCr(r, ratio)
		fill(img.Y)
		fill(img.Cb)
		fill(img.Cr)
		images["YCbCr "+name] = img
		images["part of YCbCr "+name] = img.SubImage(image.Rect(17, 9, 290, 199))
	}
	gray := image.NewGray(r)
	fill(gray.Pix)
	rgba := image.NewRGBA(r)
	fill(rgba.Pix)
	nrgba := image.NewNRGBA(r)
	fill(nrgba.Pix)
	for i := 3; i < len(nrgba.Pix); i += 16 { // some opaque and some clear ones among the rest
		nrgba.Pix[i] = 0xff
		nrgba.Pix[(i+8)%len(nrgba.Pix)|3] = 0
	}
	pal := make(color.Palette, 200)
	for i := range pal {
		pal[i] = color.NRGBA{uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256)), uint8(rng.Intn(256))}
	}
	paletted := image.NewPaletted(r, pal)
	for i := range paletted.Pix {
		paletted.Pix[i] = uint8(rng.Intn(len(pal)))
	}
	images["Gray"], images["part of Gray"] = gray, gray.SubImage(image.Rect(3, 5, 300, 200))
	images["RGBA"], images["part of RGBA"] = rgba, rgba.SubImage(image.Rect(3, 5, 300, 200))
	images["NRGBA"], images["part of NRGBA"] = nrgba, nrgba.SubImage(image.Rect(3, 5, 300, 200))
	images["Paletted"], images["part of Paletted"] = paletted, paletted.SubImage(image.Rect(3, 5, 300, 200))
	wide := image.NewNRGBA64(r) // a kind with no path of its own
	fill(wide.Pix)
	images["NRGBA64"] = wide
	for name, img := range images {
		for _, size := range []int{1, 16, 100, 128, 256} {
			got, want := scale(img, size).(*image.RGBA), scale(anyImage{img}, size).(*image.RGBA)
			if got.Bounds() != want.Bounds() || !bytes.Equal(got.Pix, want.Pix) {
				t.Errorf("%s at %d: not what At gives (%v, %v)", name, size, got.Bounds(), want.Bounds())
			}
		}
		if got := scale(img, 512); got != img {
			t.Errorf("%s: an image that fits was copied", name)
		}
	}
	// Tall, wide and tiny ones keep at least a pixel each way.
	for _, c := range [][4]int{{4000, 3, 128, 1}, {3, 4000, 1, 128}, {1000, 500, 128, 64}, {500, 1000, 64, 128}} {
		if b := scale(image.NewGray(image.Rect(0, 0, c[0], c[1])), 128).Bounds(); b.Dx() != c[2] || b.Dy() != c[3] {
			t.Errorf("%d×%d: %v", c[0], c[1], b)
		}
	}
}

// A palette index outside the palette (a damaged GIF) gives a clear pixel, not a crash.
func TestScaleWithAPaletteIndexOutside(t *testing.T) {
	img := image.NewPaletted(image.Rect(0, 0, 300, 300), color.Palette{color.White})
	for i := range img.Pix {
		img.Pix[i] = 9
	}
	out := scale(img, 100).(*image.RGBA)
	if !bytes.Equal(out.Pix, make([]byte, len(out.Pix))) {
		t.Error("pixels from outside the palette")
	}
}

// The formats still go through: a PNG with transparency, a GIF.
func TestThumbnailOfPNGAndGIF(t *testing.T) {
	root, _ := share(t)
	nrgba := image.NewNRGBA(image.Rect(0, 0, 600, 300))
	for i := 0; i < len(nrgba.Pix); i += 4 {
		copy(nrgba.Pix[i:], []byte{0, 0, 255, 255})
	}
	must(t, os.WriteFile(filepath.Join(root, "a.png"), pngOf(nrgba), 0o644))
	pal := image.NewPaletted(image.Rect(0, 0, 600, 300), color.Palette{blue, red})
	var buf bytes.Buffer
	must(t, gif.Encode(&buf, pal, nil))
	must(t, os.WriteFile(filepath.Join(root, "a.gif"), buf.Bytes(), 0o644))
	for _, name := range []string{"a.png", "a.gif"} {
		_, out, err := call(root, "fs.thumbnail", map[string]any{"path": name, "size": 128}, nil)
		must(t, err)
		img, _, err := image.Decode(bytes.NewReader(out))
		if err != nil || img.Bounds().Dx() != 128 || img.Bounds().Dy() != 64 || colourOf(img) != "blue" {
			t.Errorf("%s: %v %v", name, img, err)
		}
	}
}

// Only a few thumbnails are made at once; the others wait and leave with their request, without a child.
func TestThumbnailsRunAFewAtATime(t *testing.T) {
	var running, peak, spawned atomic.Int32
	release := make(chan struct{})
	d := Deps{Sys: sysexec.System{Files: hostFiles, Exec: sysexec.NewFake().
		On("tank/team\tfilesystem\t/tank/team\tyes\n", "zfs", "list", "-H", "-o", "name,type,mountpoint,mounted", "-r", "-t", "filesystem,volume", "tank/team")},
		Pools: validate.NewPools("tank"),
		Spawn: func(context.Context, Cred, Request, io.Reader, func(any) (io.Writer, error)) (any, error) {
			spawned.Add(1)
			n := running.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			<-release
			running.Add(-1)
			return map[string]any{"type": "image/jpeg", "width": 1, "height": 1, "size": 0}, nil
		}}
	h := optest.New(t, Ops(d))
	const calls = 20
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan *apierr.Error, calls)
	for i := 0; i < calls; i++ {
		go func() {
			_, aerr := h.Reg.InvokeBinary(ctx, "fs.thumbnail", requestOf(`{"account":"alice","dataset":"tank/team","path":"a.jpg"}`), nil, nil)
			results <- aerr
		}()
	}
	for start := time.Now(); running.Load() != MaxThumbnails; time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d children run", running.Load())
		}
	}
	time.Sleep(100 * time.Millisecond)
	if n := spawned.Load(); n != MaxThumbnails {
		t.Fatalf("%d children were started with %d allowed at once", n, MaxThumbnails)
	}
	// Another operation of the family does not wait for them.
	done := make(chan struct{})
	go func() {
		defer close(done)
		close(release) // let every child end from here on
		<-results
	}()
	<-done
	for i := 1; i < calls; i++ {
		select {
		case aerr := <-results:
			if aerr != nil {
				t.Errorf("a call that waited: %v", aerr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a waiting call was never served")
		}
	}
	if p := peak.Load(); p != MaxThumbnails || spawned.Load() != calls {
		t.Errorf("at most %d at once, %d children in all", p, spawned.Load())
	}

	// A call that waits leaves when its request ends, and no child is started for it.
	release = make(chan struct{})
	spawned.Store(0)
	ctx2, cancel2 := context.WithCancel(context.Background())
	for i := 0; i < MaxThumbnails+5; i++ {
		go func() {
			_, aerr := h.Reg.InvokeBinary(ctx2, "fs.thumbnail", requestOf(`{"account":"alice","dataset":"tank/team","path":"a.jpg"}`), nil, nil)
			results <- aerr
		}()
	}
	for start := time.Now(); running.Load() != MaxThumbnails; time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatalf("%d children run", running.Load())
		}
	}
	cancel2()
	for i := 0; i < 5; i++ {
		select {
		case aerr := <-results:
			if aerr == nil || aerr.Code != apierr.Busy {
				t.Errorf("a call whose request ended: %v", aerr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("a waiting call outlived its request")
		}
	}
	close(release)
	for i := 0; i < MaxThumbnails; i++ {
		<-results
	}
	if n := spawned.Load(); n != MaxThumbnails {
		t.Errorf("%d children, want %d", n, MaxThumbnails)
	}
}

func BenchmarkScale(b *testing.B) {
	src := image.NewYCbCr(image.Rect(0, 0, 4000, 3000), image.YCbCrSubsampleRatio420)
	b.Run("pixel arrays", func(b *testing.B) {
		for b.Loop() {
			scale(src, 256)
		}
	})
	b.Run("At", func(b *testing.B) {
		for b.Loop() {
			scale(anyImage{src}, 256)
		}
	})
}

// BenchmarkThumbnail compares the two ways to the thumbnail of a 12-megapixel JPEG.
func BenchmarkThumbnail(b *testing.B) {
	picture := solidJPEG(b, 4000, 3000, blue)
	for name, data := range map[string][]byte{"decoded": picture,
		"from the preview": withExif(picture, exifWith(binary.LittleEndian, solidJPEG(b, 320, 240, red)))} {
		root := b.TempDir()
		if err := os.WriteFile(filepath.Join(root, "p.jpg"), data, 0o644); err != nil {
			b.Fatal(err)
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if _, _, err := call(root, "fs.thumbnail", map[string]any{"path": "p.jpg", "size": 128}, nil); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
