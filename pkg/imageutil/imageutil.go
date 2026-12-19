// Package imageutil normalizes an uploaded raster to a fixed-size square WebP.
// It is the single home of the decode → center-crop → scale → encode pipeline
// shared by pkg/avatar (user photos) and pkg/branding (instance + app icons),
// so the two never drift in crop logic, input guards, format, or quality.
//
// WebP encoding uses gen2brain/webp (libwebp compiled to WASM, run via the
// pure-Go wazero runtime). Build with the `nodynamic` tag so it never tries to
// dlopen a system libwebp — embedded WASM only, no cgo. Importing this package
// also registers the WebP decoder with image.Decode (via gen2brain/webp's init).
package imageutil

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	_ "image/gif"  // decode uploaded GIFs
	_ "image/jpeg" // decode uploaded JPEGs
	_ "image/png"  // decode uploaded PNGs

	"github.com/gen2brain/webp"
	"golang.org/x/image/draw"
)

const (
	// Size is the stored edge for photo-like surfaces (user avatars, instance
	// icon). Square, 512×512.
	Size = 512
	// IconSize is the stored edge for app/provider marks (OIDC client, SAML SP,
	// upstream IdP). These render at ≤64px, so 128² is ample and keeps the
	// lossless-WebP marks small.
	IconSize = 128
	// MaxInputBytes, MaxInputDim and MaxInputPixels bound the decode work.
	// The dimensions are read from the header before any pixel is decoded,
	// because the decoders allocate the whole declared canvas up front.
	// 25 megapixels holds a 24 MP phone photo; the worst case it admits, a
	// 16-bit RGBA PNG, decodes into 200 MB.
	MaxInputBytes  = 5 << 20
	MaxInputDim    = 10000
	MaxInputPixels = 25_000_000
	// webpQuality 90 is a deliberate step above the old 85: icons are flat-colour
	// marks where edge fidelity matters, and photos benefit too. Method 6 is the
	// slowest/best encode (these run once, at upload). Exact preserves RGB in
	// fully-transparent areas so a logo's halo can't bleed.
	webpQuality = 90
	webpMethod  = 6
)

var (
	ErrTooLarge     = errors.New("imageutil: input too large")
	ErrInvalidImage = errors.New("imageutil: invalid or unsupported image")
)

// DecodeCropScale decodes raw, validates its dimensions, center-crops to the
// largest centred square, and scales to size×size, returning STRAIGHT-alpha
// NRGBA.
//
// The scale runs in premultiplied space (image.RGBA + draw.Over) so alpha-
// weighted resampling of anti-aliased edges is correct, then the result is
// converted to NRGBA. This matters because the WebP encoder feeds img.Pix
// verbatim to libwebp's WebPPictureImportRGBA, which expects NON-premultiplied
// RGBA: handing it a premultiplied image.RGBA darkens semi-transparent edge
// pixels (a grey/black fringe around transparent logos). NRGBA carries the
// straight values libwebp wants, so the transparent background and soft edges
// survive intact.
func DecodeCropScale(raw []byte, size int) (*image.NRGBA, error) {
	if len(raw) > MaxInputBytes {
		return nil, ErrTooLarge
	}
	if _, err := decodeConfig(raw); err != nil {
		return nil, err
	}
	src, _, derr := image.Decode(bytes.NewReader(raw))
	if derr != nil {
		return nil, ErrInvalidImage
	}
	b := src.Bounds()
	if !withinLimits(b.Dx(), b.Dy()) {
		return nil, ErrInvalidImage
	}
	square := cropSquare(src)
	premul := image.NewRGBA(image.Rect(0, 0, size, size))
	draw.CatmullRom.Scale(premul, premul.Bounds(), square, square.Bounds(), draw.Over, nil)
	dst := image.NewNRGBA(premul.Bounds())
	draw.Draw(dst, dst.Bounds(), premul, image.Point{}, draw.Src)
	return dst, nil
}

// EncodeWebP encodes img as WebP and returns the bytes + a sha256 etag over
// them. lossless is for flat-colour marks with hard edges + transparency
// (icons) where lossy chroma bleed would smear the alpha edge; lossy (quality
// 90) is for photographic surfaces (avatars). Exact preserves RGB in fully-
// transparent areas either way.
func EncodeWebP(img image.Image, lossless bool) (out []byte, etag string, err error) {
	var buf bytes.Buffer
	opts := webp.Options{Method: webpMethod, Exact: true, Lossless: lossless}
	if !lossless {
		opts.Quality = webpQuality
	}
	if eerr := webp.Encode(&buf, img, opts); eerr != nil {
		return nil, "", ErrInvalidImage
	}
	out = buf.Bytes()
	sum := sha256.Sum256(out)
	return out, hex.EncodeToString(sum[:]), nil
}

// ProcessSquareWebP is DecodeCropScale followed by EncodeWebP: raw bytes in,
// size×size WebP + etag out. Use this when you only need the encoded bytes; when
// you also need the decoded image (e.g. to derive an accent), call DecodeCropScale
// once and pass its result to EncodeWebP yourself.
func ProcessSquareWebP(raw []byte, size int, lossless bool) (out []byte, etag string, err error) {
	img, derr := DecodeCropScale(raw, size)
	if derr != nil {
		return nil, "", derr
	}
	return EncodeWebP(img, lossless)
}

// ValidateRaw verifies raw is a web-renderable image within the size and
// dimension limits WITHOUT decoding pixels or re-encoding. It is for assets that
// must be served back byte-for-byte (the login-page background): the bytes are
// never transformed, only sniffed via image.DecodeConfig. It returns a sha256-hex
// etag over the unmodified bytes.
//
// Rejects: oversize input (ErrTooLarge); anything DecodeConfig can't parse, a
// format outside {png, jpeg, webp}, or out-of-range dimensions (ErrInvalidImage).
func ValidateRaw(raw []byte) (etag string, err error) {
	if len(raw) > MaxInputBytes {
		return "", ErrTooLarge
	}
	format, err := decodeConfig(raw)
	if err != nil {
		return "", err
	}
	switch format {
	case "png", "jpeg", "webp":
	default:
		return "", ErrInvalidImage
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), nil
}

// decodeConfig reads raw's header and checks the declared size against the
// limits, so nothing is decoded for an image that would not be accepted.
func decodeConfig(raw []byte) (format string, err error) {
	cfg, format, derr := image.DecodeConfig(bytes.NewReader(raw))
	if derr != nil || !withinLimits(cfg.Width, cfg.Height) {
		return "", ErrInvalidImage
	}
	return format, nil
}

func withinLimits(w, h int) bool {
	return w > 0 && h > 0 && w <= MaxInputDim && h <= MaxInputDim && w*h <= MaxInputPixels
}

// cropSquare center-crops src to its largest centred square.
func cropSquare(src image.Image) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w == h {
		return src
	}
	edge := w
	if h < w {
		edge = h
	}
	x0 := b.Min.X + (w-edge)/2
	y0 := b.Min.Y + (h-edge)/2
	rect := image.Rect(x0, y0, x0+edge, y0+edge)
	type subImager interface {
		SubImage(r image.Rectangle) image.Image
	}
	if si, ok := src.(subImager); ok {
		return si.SubImage(rect)
	}
	dst := image.NewRGBA(image.Rect(0, 0, edge, edge))
	draw.Copy(dst, image.Point{}, src, rect, draw.Src, nil)
	return dst
}
