package main

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"log"
	"math"
	"os"
	"path/filepath"
)

func loadSourceImage(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	return img, err
}

// sampleAreaBilinear samples a center-square cropped region of src using area averaging
// when downscaling (for crisp 16/32/48px icons) and bilinear filtering when upscaling.
func renderFromSource(src image.Image, size int) *image.NRGBA {
	dst := image.NewNRGBA(image.Rect(0, 0, size, size))
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	side := sw
	if sh < side {
		side = sh
	}
	cropX0 := float64(b.Min.X) + float64(sw-side)*0.5
	cropY0 := float64(b.Min.Y) + float64(sh-side)*0.5

	s := float64(size)
	pad := s * 0.02
	inner := s - 2*pad
	if inner <= 0 {
		inner = s
		pad = 0
	}
	cx, cy := s*0.5, s*0.5
	half := inner * 0.5
	radius := inner * 0.20

	scale := float64(side) / inner

	sampleNRGBA := func(ix, iy int) (float64, float64, float64, float64) {
		if ix < b.Min.X {
			ix = b.Min.X
		} else if ix >= b.Max.X {
			ix = b.Max.X - 1
		}
		if iy < b.Min.Y {
			iy = b.Min.Y
		} else if iy >= b.Max.Y {
			iy = b.Max.Y - 1
		}
		c := color.NRGBAModel.Convert(src.At(ix, iy)).(color.NRGBA)
		return float64(c.R), float64(c.G), float64(c.B), float64(c.A)
	}

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5

			// Anti-aliased rounded-square mask
			qx := math.Abs(fx-cx) - (half - radius)
			qy := math.Abs(fy-cy) - (half - radius)
			outDist := math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - radius
			if outDist > 1.0 {
				continue
			}
			maskAlpha := 1.0
			if outDist > 0 {
				maskAlpha = 1.0 - outDist
			}

			// Map pixel coordinate to source square coordinates
			ux := (fx - pad) / inner
			uy := (fy - pad) / inner
			if ux < 0 {
				ux = 0
			} else if ux > 1 {
				ux = 1
			}
			if uy < 0 {
				uy = 0
			} else if uy > 1 {
				uy = 1
			}

			var r, g, bl, a float64
			if scale > 1.25 {
				// Box area-averaging over [sx0..sx1, sy0..sy1] for clean downsampling
				sx0 := cropX0 + math.Max(0, (fx-0.5-pad)/inner)*float64(side)
				sx1 := cropX0 + math.Min(1, (fx+0.5-pad)/inner)*float64(side)
				sy0 := cropY0 + math.Max(0, (fy-0.5-pad)/inner)*float64(side)
				sy1 := cropY0 + math.Min(1, (fy+0.5-pad)/inner)*float64(side)
				ix0 := int(math.Floor(sx0))
				ix1 := int(math.Ceil(sx1))
				iy0 := int(math.Floor(sy0))
				iy1 := int(math.Ceil(sy1))
				if ix1 <= ix0 {
					ix1 = ix0 + 1
				}
				if iy1 <= iy0 {
					iy1 = iy0 + 1
				}
				var cnt float64
				for py := iy0; py < iy1; py++ {
					for px := ix0; px < ix1; px++ {
						sr, sg, sb, sa := sampleNRGBA(px, py)
						r += sr
						g += sg
						bl += sb
						a += sa
						cnt++
					}
				}
				r /= cnt
				g /= cnt
				bl /= cnt
				a /= cnt
			} else {
				// Bilinear sampling
				sx := cropX0 + ux*float64(side-1)
				sy := cropY0 + uy*float64(side-1)
				x0 := int(math.Floor(sx))
				y0 := int(math.Floor(sy))
				tx := sx - float64(x0)
				ty := sy - float64(y0)
				r00, g00, b00, a00 := sampleNRGBA(x0, y0)
				r10, g10, b10, a10 := sampleNRGBA(x0+1, y0)
				r01, g01, b01, a01 := sampleNRGBA(x0, y0+1)
				r11, g11, b11, a11 := sampleNRGBA(x0+1, y0+1)
				lerp := func(v00, v10, v01, v11 float64) float64 {
					top := v00*(1-tx) + v10*tx
					bot := v01*(1-tx) + v11*tx
					return top*(1-ty) + bot*ty
				}
				r = lerp(r00, r10, r01, r11)
				g = lerp(g00, g10, g01, g11)
				bl = lerp(b00, b10, b01, b11)
				a = lerp(a00, a10, a01, a11)
			}

			dst.SetNRGBA(x, y, color.NRGBA{
				R: clampByte(r),
				G: clampByte(g),
				B: clampByte(bl),
				A: clampByte((a / 255.0) * maskAlpha * 255.0),
			})
		}
	}
	return dst
}

// renderFallbackIcon draws a geometric fallback icon if assets/source_icon.jpg is missing.
func renderFallbackIcon(size int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	s := float64(size)
	cx, cy := s*0.5, s*0.5
	radius := s * 0.22
	pad := s * 0.035
	half := s*0.5 - pad

	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			fx, fy := float64(x)+0.5, float64(y)+0.5
			qx := math.Abs(fx-cx) - (half - radius)
			qy := math.Abs(fy-cy) - (half - radius)
			outDist := math.Hypot(math.Max(qx, 0), math.Max(qy, 0)) + math.Min(math.Max(qx, qy), 0) - radius
			if outDist > 1.0 {
				continue
			}
			alpha := 1.0
			if outDist > 0 {
				alpha = 1.0 - outDist
			}
			img.SetNRGBA(x, y, color.NRGBA{R: 16, G: 32, B: 56, A: clampByte(alpha * 255.0)})
		}
	}
	return img
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func encodePNG(img image.Image) []byte {
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		log.Fatalf("png encode: %v", err)
	}
	return buf.Bytes()
}

func encodeDIB(img *image.NRGBA) []byte {
	w := img.Bounds().Dx()
	h := img.Bounds().Dy()
	xorSize := w * h * 4
	andRowBytes := ((w + 31) / 32) * 4
	andSize := andRowBytes * h

	buf := make([]byte, 40+xorSize+andSize)
	binary.LittleEndian.PutUint32(buf[0:4], 40)
	binary.LittleEndian.PutUint32(buf[4:8], uint32(w))
	binary.LittleEndian.PutUint32(buf[8:12], uint32(h*2))
	binary.LittleEndian.PutUint16(buf[12:14], 1)
	binary.LittleEndian.PutUint16(buf[14:16], 32)
	binary.LittleEndian.PutUint32(buf[20:24], uint32(xorSize+andSize))

	off := 40
	for y := h - 1; y >= 0; y-- {
		for x := 0; x < w; x++ {
			c := img.NRGBAAt(x, y)
			buf[off] = c.B
			buf[off+1] = c.G
			buf[off+2] = c.R
			buf[off+3] = c.A
			off += 4
		}
	}
	andOff := 40 + xorSize
	for y := h - 1; y >= 0; y-- {
		rowStart := andOff + (h-1-y)*andRowBytes
		for x := 0; x < w; x++ {
			if img.NRGBAAt(x, y).A < 128 {
				buf[rowStart+x/8] |= 1 << (7 - (x % 8))
			}
		}
	}
	return buf
}

type icoImageEntry struct {
	w, h int
	data []byte
}

func makeICOEntries(images []*image.NRGBA) []icoImageEntry {
	entries := make([]icoImageEntry, len(images))
	for i, img := range images {
		w := img.Bounds().Dx()
		h := img.Bounds().Dy()
		var data []byte
		if w >= 256 {
			data = encodePNG(img)
		} else {
			data = encodeDIB(img)
		}
		entries[i] = icoImageEntry{w: w, h: h, data: data}
	}
	return entries
}

func buildICO(entries []icoImageEntry) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(len(entries)))

	offset := uint32(6 + 16*len(entries))
	for _, e := range entries {
		wb, hb := byte(e.w), byte(e.h)
		if e.w >= 256 {
			wb = 0
		}
		if e.h >= 256 {
			hb = 0
		}
		buf.WriteByte(wb)
		buf.WriteByte(hb)
		buf.WriteByte(0)
		buf.WriteByte(0)
		_ = binary.Write(&buf, binary.LittleEndian, uint16(1))
		_ = binary.Write(&buf, binary.LittleEndian, uint16(32))
		_ = binary.Write(&buf, binary.LittleEndian, uint32(len(e.data)))
		_ = binary.Write(&buf, binary.LittleEndian, offset)
		offset += uint32(len(e.data))
	}
	for _, e := range entries {
		buf.Write(e.data)
	}
	return buf.Bytes()
}

func buildICNS(renderFn func(int) *image.NRGBA) []byte {
	type icnsEntry struct {
		ostype string
		size   int
	}
	specs := []icnsEntry{
		{"icp4", 16},
		{"icp5", 32},
		{"icp6", 64},
		{"ic07", 128},
		{"ic08", 256},
		{"ic09", 512},
		{"ic10", 1024},
	}

	var body bytes.Buffer
	for _, sp := range specs {
		pngData := encodePNG(renderFn(sp.size))
		body.WriteString(sp.ostype)
		_ = binary.Write(&body, binary.BigEndian, uint32(8+len(pngData)))
		body.Write(pngData)
	}

	var out bytes.Buffer
	out.WriteString("icns")
	_ = binary.Write(&out, binary.BigEndian, uint32(8+body.Len()))
	out.Write(body.Bytes())
	return out.Bytes()
}

func buildWindowsRsrcSYSO(entries []icoImageEntry) []byte {
	n := len(entries)

	var grp bytes.Buffer
	_ = binary.Write(&grp, binary.LittleEndian, uint16(0))
	_ = binary.Write(&grp, binary.LittleEndian, uint16(1))
	_ = binary.Write(&grp, binary.LittleEndian, uint16(n))
	for i, e := range entries {
		wb, hb := byte(e.w), byte(e.h)
		if e.w >= 256 {
			wb = 0
		}
		if e.h >= 256 {
			hb = 0
		}
		grp.WriteByte(wb)
		grp.WriteByte(hb)
		grp.WriteByte(0)
		grp.WriteByte(0)
		_ = binary.Write(&grp, binary.LittleEndian, uint16(1))
		_ = binary.Write(&grp, binary.LittleEndian, uint16(32))
		_ = binary.Write(&grp, binary.LittleEndian, uint32(len(e.data)))
		_ = binary.Write(&grp, binary.LittleEndian, uint16(i+1))
	}
	grpData := grp.Bytes()

	rootOff := uint32(0)
	iconTypeDirOff := rootOff + 32
	grpTypeDirOff := iconTypeDirOff + uint32(16+n*8)
	iconLangDirsOff := grpTypeDirOff + 24
	grpLangDirOff := iconLangDirsOff + uint32(n*24)
	dataEntriesOff := grpLangDirOff + 24
	blobsStartOff := dataEntriesOff + uint32((n+1)*16)

	blobOffsets := make([]uint32, n+1)
	curOff := blobsStartOff
	for i, e := range entries {
		blobOffsets[i] = curOff
		curOff += uint32((len(e.data) + 3) &^ 3)
	}
	blobOffsets[n] = curOff
	curOff += uint32((len(grpData) + 3) &^ 3)
	totalRsrcSize := curOff

	rsrc := make([]byte, totalRsrcSize)
	writeDir := func(off uint32, numIDEntries uint16) {
		binary.LittleEndian.PutUint16(rsrc[off+14:off+16], numIDEntries)
	}
	writeDirEntry := func(off uint32, id uint32, val uint32) {
		binary.LittleEndian.PutUint32(rsrc[off:off+4], id)
		binary.LittleEndian.PutUint32(rsrc[off+4:off+8], val)
	}

	const subDirFlag = uint32(0x80000000)

	writeDir(rootOff, 2)
	writeDirEntry(rootOff+16, 3, subDirFlag|iconTypeDirOff)
	writeDirEntry(rootOff+24, 14, subDirFlag|grpTypeDirOff)

	writeDir(iconTypeDirOff, uint16(n))
	for i := 0; i < n; i++ {
		langOff := iconLangDirsOff + uint32(i*24)
		writeDirEntry(iconTypeDirOff+16+uint32(i*8), uint32(i+1), subDirFlag|langOff)
		writeDir(langOff, 1)
		deOff := dataEntriesOff + uint32(i*16)
		writeDirEntry(langOff+16, 0x0409, deOff)
	}

	writeDir(grpTypeDirOff, 1)
	writeDirEntry(grpTypeDirOff+16, 1, subDirFlag|grpLangDirOff)
	writeDir(grpLangDirOff, 1)
	grpDEOff := dataEntriesOff + uint32(n*16)
	writeDirEntry(grpLangDirOff+16, 0x0409, grpDEOff)

	var relocs bytes.Buffer
	writeDataEntry := func(idx int, blob []byte) {
		deOff := dataEntriesOff + uint32(idx*16)
		binary.LittleEndian.PutUint32(rsrc[deOff:deOff+4], blobOffsets[idx])
		binary.LittleEndian.PutUint32(rsrc[deOff+4:deOff+8], uint32(len(blob)))
		copy(rsrc[blobOffsets[idx]:], blob)

		_ = binary.Write(&relocs, binary.LittleEndian, deOff)
		_ = binary.Write(&relocs, binary.LittleEndian, uint32(0))
		_ = binary.Write(&relocs, binary.LittleEndian, uint16(3))
	}
	for i, e := range entries {
		writeDataEntry(i, e.data)
	}
	writeDataEntry(n, grpData)

	const fileHdrSize = 20
	const secHdrSize = 40
	rawPtr := uint32(fileHdrSize + secHdrSize)
	relocPtr := rawPtr + totalRsrcSize
	numRelocs := uint16(n + 1)
	symTabPtr := relocPtr + uint32(numRelocs)*10

	var coff bytes.Buffer
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0x8664))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(1))
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&coff, binary.LittleEndian, symTabPtr)
	_ = binary.Write(&coff, binary.LittleEndian, uint32(1))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))

	var secName [8]byte
	copy(secName[:], ".rsrc")
	coff.Write(secName[:])
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&coff, binary.LittleEndian, totalRsrcSize)
	_ = binary.Write(&coff, binary.LittleEndian, rawPtr)
	_ = binary.Write(&coff, binary.LittleEndian, relocPtr)
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&coff, binary.LittleEndian, numRelocs)
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0x40000040))

	coff.Write(rsrc)
	coff.Write(relocs.Bytes())

	coff.Write(secName[:])
	_ = binary.Write(&coff, binary.LittleEndian, uint32(0))
	_ = binary.Write(&coff, binary.LittleEndian, int16(1))
	_ = binary.Write(&coff, binary.LittleEndian, uint16(0))
	coff.WriteByte(3)
	coff.WriteByte(0)

	_ = binary.Write(&coff, binary.LittleEndian, uint32(4))

	return coff.Bytes()
}

func main() {
	if err := os.MkdirAll("assets", 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("cmd", "icom-tci-gui"), 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("internal", "web", "static"), 0755); err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join("src-tauri", "icons"), 0755); err != nil {
		log.Fatal(err)
	}

	renderFn := renderFallbackIcon
	srcPath := filepath.Join("assets", "source_icon.jpg")
	if srcImg, err := loadSourceImage(srcPath); err == nil {
		log.Printf("Loaded custom icon source: %s (%dx%d)", srcPath, srcImg.Bounds().Dx(), srcImg.Bounds().Dy())
		renderFn = func(size int) *image.NRGBA {
			return renderFromSource(srcImg, size)
		}
	} else {
		log.Printf("Using fallback icon (%v)", err)
	}

	i1024 := renderFn(1024)
	i512 := renderFn(512)
	i256 := renderFn(256)
	i128 := renderFn(128)
	i48 := renderFn(48)
	i32 := renderFn(32)
	i16 := renderFn(16)

	png512 := encodePNG(i512)
	png256 := encodePNG(i256)
	png128 := encodePNG(i128)
	png32 := encodePNG(i32)
	icnsData := buildICNS(renderFn)
	entries := makeICOEntries([]*image.NRGBA{i256, i48, i32, i16})
	icoData := buildICO(entries)
	sysoData := buildWindowsRsrcSYSO(entries)

	writes := map[string][]byte{
		filepath.Join("assets", "icon_1024.png"):                         encodePNG(i1024),
		filepath.Join("assets", "tray_32.png"):                           png32,
		filepath.Join("assets", "AppIcon.icns"):                          icnsData,
		filepath.Join("assets", "app.ico"):                               icoData,
		filepath.Join("cmd", "icom-tci-gui", "app.ico"):                  icoData,
		filepath.Join("cmd", "icom-tci-gui", "rsrc_windows_amd64.syso"): sysoData,
		filepath.Join("internal", "web", "static", "icon.png"):           png256,
		filepath.Join("internal", "web", "static", "favicon.ico"):        icoData,
		filepath.Join("src-tauri", "icons", "32x32.png"):                 png32,
		filepath.Join("src-tauri", "icons", "128x128.png"):               png128,
		filepath.Join("src-tauri", "icons", "128x128@2x.png"):            png256,
		filepath.Join("src-tauri", "icons", "icon.png"):                  png512,
		filepath.Join("src-tauri", "icons", "icon.icns"):                 icnsData,
		filepath.Join("src-tauri", "icons", "icon.ico"):                  icoData,
	}

	for path, data := range writes {
		if err := os.WriteFile(path, data, 0644); err != nil {
			log.Fatalf("write %s: %v", path, err)
		}
	}
	log.Println("Generated custom icons, AppIcon.icns, app.ico, web favicon, and rsrc_windows_amd64.syso")
}
