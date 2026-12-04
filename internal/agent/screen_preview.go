package agent

import (
	"time"

	"github.com/gsoultan/argus/internal/rdp"
)

/*
A whole screen sent first as a preview.

A whole screen goes when sharing starts and when the browser asks again (a
refresh). Exactly, a tile of a photograph or a gradient -- a wallpaper,
mostly -- costs nearly what its raw pixels do: 12 KB, and a 1080p
wallpaper six megabytes. The browser drew it as it came, a band at a time
from the top, for seconds on a good link and a minute on a slow one.

So on a whole-screen frame a tile whose exact encoding is large goes as a
mosaic instead: each 8 by 8 block of it one colour, its average, which is
a few hundred bytes. The screen is all there at once, soft where a
photograph is, and those tiles are sharpened, exactly, as the link allows,
by the sharpener that sharpens H.264 pictures. On a slow link every tile
but the cheapest goes as a mosaic, text too: the screen's layout first,
then its letters, beats the screen a band at a time.
*/

const (
	// previewOver is the exact encoding over which a tile of a whole
	// screen goes as a mosaic first; previewOverSlow is the same on a link
	// the agent has measured, where every byte waits on the link.
	previewOver     = 6 << 10
	previewOverSlow = 1 << 10
	// previewBlock is the side of a mosaic's blocks, in pixels.
	previewBlock = 8
)

// preview encodes jobs exactly and turns each that came to more than over
// bytes into a mosaic, marked for sharpening from now. It returns how many
// it turned.
func (d *screenDiffer) preview(s screenShot, jobs []tileJob, sharp *screenSharpener, over int, now time.Time) int {
	d.encode(s, jobs)
	n := 0
	for i := range jobs {
		if len(jobs[i].frame) <= over {
			continue
		}
		jobs[i].preview, jobs[i].frame = true, nil
		sharp.mark(jobs[i].index, now)
		n++
	}
	return n
}

// encodeMosaic is tile j of s as a mosaic, a display frame. encode has
// given each worker its buffer.
func (d *screenDiffer) encodeMosaic(worker int, s screenShot, j tileJob) []byte {
	m := d.mosaics[worker]
	stride := j.w * 4
	for by := 0; by < j.h; by += previewBlock {
		for bx := 0; bx < j.w; bx += previewBlock {
			bw, bh := min(previewBlock, j.w-bx), min(previewBlock, j.h-by)
			var sb, sg, sr int
			for y := range bh {
				row := (j.y+by+y)*s.stride + (j.x+bx)*4
				for x := range bw {
					p := s.fb[row+x*4:]
					sb, sg, sr = sb+int(p[0]), sg+int(p[1]), sr+int(p[2])
				}
			}
			n := bw * bh
			b, g, r := byte(sb/n), byte(sg/n), byte(sr/n)
			for y := range bh {
				row := (by+y)*stride + bx*4
				for x := range bw {
					o := row + x*4
					m[o], m[o+1], m[o+2], m[o+3] = b, g, r, 0
				}
			}
		}
	}
	bm := rdp.CompressRect(d.scratch[worker], m, stride, 0, 0, j.w, j.h)
	d.scratch[worker] = bm.Data[:0]
	bm.X, bm.Y = j.x, j.y
	return rdp.EncodeBitmap(bm)
}
