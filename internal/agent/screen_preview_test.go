package agent

import (
	"bytes"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"testing"
	"time"

	"github.com/gsoultan/argus/internal/rdp"
)

// wallpaper is a gradient with grain, as a photograph is: exactly, each of
// its tiles costs nearly what its raw pixels do.
func wallpaper(w, h int) []byte {
	rng := rand.New(rand.NewPCG(3, 4))
	fb := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			o := (y*w + x) * 4
			fb[o] = byte(120 + y*100/h + rng.IntN(6))
			fb[o+1] = byte(40 + x*60/w + rng.IntN(6))
			fb[o+2] = byte(10 + rng.IntN(6))
		}
	}
	return fb
}

// The first picture of a share used to come exactly, tile by tile: a
// wallpaper is megabytes that way, and the browser drew it a band at a
// time from the top while the rest of the screen stayed black, for
// seconds on a good link and a minute on a slow one. Now it all comes at
// once as a mosaic, small, and each costly tile then comes again exactly.
func TestScreenFirstPictureIsAWholePreviewThenExact(t *testing.T) {
	const w, h = 1024, 512
	screen := newFakeScreen(w, h, 0)
	screen.fb = wallpaper(w, h)
	tiles := (w / screenTile) * (h / screenTile)
	exact := map[[2]int][]byte{}
	total := 0
	for ty := 0; ty < h; ty += screenTile {
		for tx := 0; tx < w; tx += screenTile {
			b := rdp.EncodeBitmap(rdp.CompressRect(nil, screen.fb, w*4, tx, ty, screenTile, screenTile))
			exact[[2]int{tx, ty}] = b
			total += len(b)
		}
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	served := make(chan struct{})
	go func() {
		_ = serveScreen(screen, func() screenInputer { return screen }, inR, outW, testPace, nil)
		_ = outW.Close()
		close(served)
	}()
	defer func() {
		_ = inW.Close()
		go func() { _, _ = io.Copy(io.Discard, outR) }()
		<-served
	}()
	// A still screen sends nothing once it is sharp: give up waiting then.
	give := time.AfterFunc(10*time.Second, func() { _ = outR.CloseWithError(io.ErrUnexpectedEOF) })
	defer give.Stop()

	// frame reads one frame's tiles, by where they go, and its bytes.
	frame := func() (map[[2]int][]byte, int) {
		got, n := map[[2]int][]byte{}, 0
		for {
			typ, p, err := readScreenMsg(outR)
			if err != nil {
				t.Fatalf("the helper stopped: %v", err)
			}
			switch typ {
			case scrRects:
				n += len(p)
				for len(p) >= rdp.FrameHeaderSize {
					x, y := int(binary.LittleEndian.Uint16(p[2:])), int(binary.LittleEndian.Uint16(p[4:]))
					size := rdp.FrameHeaderSize + (int(binary.LittleEndian.Uint16(p[10:12]))+3)&^3
					got[[2]int{x, y}] = p[:size]
					p = p[size:]
				}
			case scrFrame:
				if err := writeScreenMsg(inW, scrNext, nil); err != nil {
					t.Fatal(err)
				}
				return got, n
			}
		}
	}
	if typ, _, err := readScreenMsg(outR); err != nil || typ != scrSize {
		t.Fatalf("the helper began with message %d, %v", typ, err)
	}

	first, n := frame()
	if len(first) != tiles {
		t.Fatalf("the first picture had %d of %d tiles", len(first), tiles)
	}
	t.Logf("the first picture: %d bytes; exactly, %d", n, total)
	if n > total/10 {
		t.Errorf("the first picture was %d bytes; exactly it is %d, and a preview should be a tenth of that at most", n, total)
	}
	sharp := 0
	for k, b := range first {
		if bytes.Equal(b, exact[k]) {
			sharp++
		}
	}
	for sharp < tiles {
		next, _ := frame()
		for k, b := range next {
			if !bytes.Equal(b, exact[k]) {
				t.Fatalf("tile %v came again, but not exactly", k)
			}
			if !bytes.Equal(first[k], exact[k]) {
				first[k] = b
				sharp++
			}
		}
	}
}
