package x1cpreview

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
)

// Bounds of a Thumbnail.
const (
	ThumbnailMaxSide  = 120
	ThumbnailMaxBytes = 64 << 10
)

// Thumbnail returns a newly encoded PNG of exactly plate N's thumbnail, at most ThumbnailMaxSide pixels per side and
// ThumbnailMaxBytes long. Only pixels are carried over, never a chunk of the source, so no metadata survives. It
// returns nil if PNG refuses the source or the result does not fit.
func Thumbnail(archive []byte, plate int) []byte {
	if plate <= 0 {
		return nil
	}
	data := PNG(archive, plate)
	if data == nil {
		return nil
	}
	source, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, shrink(source, ThumbnailMaxSide)); err != nil || buffer.Len() > ThumbnailMaxBytes {
		return nil
	}
	return buffer.Bytes()
}

// shrink copies source into an 8-bit image no longer than side on either side, keeping its aspect ratio and never
// enlarging it. Each pixel is the average of the source pixels it covers.
func shrink(source image.Image, side int) *image.NRGBA {
	bounds := source.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	if longest := max(width, height); longest > side {
		width, height = max(1, width*side/longest), max(1, height*side/longest)
	}
	out := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		top, bottom := bounds.Min.Y+y*bounds.Dy()/height, bounds.Min.Y+(y+1)*bounds.Dy()/height
		for x := range width {
			left, right := bounds.Min.X+x*bounds.Dx()/width, bounds.Min.X+(x+1)*bounds.Dx()/width
			// RGBA is alpha-premultiplied, so transparent pixels add no colour.
			var red, green, blue, alpha uint64
			for sy := top; sy < bottom; sy++ {
				for sx := left; sx < right; sx++ {
					r, g, b, a := source.At(sx, sy).RGBA()
					red, green, blue, alpha = red+uint64(r), green+uint64(g), blue+uint64(b), alpha+uint64(a)
				}
			}
			n := uint64((bottom - top) * (right - left))
			out.Set(x, y, color.RGBA64{R: uint16(red / n), G: uint16(green / n), B: uint16(blue / n), A: uint16(alpha / n)})
		}
	}
	return out
}
