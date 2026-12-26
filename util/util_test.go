package util

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
	"gorm.io/gorm"
)

// Invite codes already issued must keep their ids: a change of alphabet, shuffle
// or arithmetic fails here. The pairs were produced by the code that issued them.
func TestIssuedCodesKeepTheirIds(t *testing.T) {
	const seed2 = 819238123123123
	for _, set := range []struct {
		length        uint8
		seed          int64
		caseSensitive bool
		pairs         map[uint64]string
	}{
		{6, 42, false, map[uint64]string{0: "SSSSSS", 1: "Q4BF7Q", 2: "7E2NB7", 12345: "VABCDJ", 1073741823: "KJM9AD"}},
		{8, 42, true, map[uint64]string{1: "KmwKUkBH", 12345: "usjvXz2Q", 83733937890624: "2CNyfAaq"}},
		{6, seed2, false, map[uint64]string{0: "XXXXXX", 1: "YH9D8Y", 2: "8GT298", 12345: "SV9WKJ", 1000000: "XXXK3C", 1073741823: "PJUAVK"}},
	} {
		g, err := NewNumEncoder(set.length, set.seed, set.caseSensitive)
		if err != nil {
			t.Fatal(err)
		}
		for id, code := range set.pairs {
			if got, err := g.Encode(id); err != nil || got != code {
				t.Errorf("seed %d: Encode(%d) = %q, %v; want %q", set.seed, id, got, err, code)
			}
			inputs := []string{code}
			if !set.caseSensitive {
				inputs = append(inputs, strings.ToLower(code))
			}
			for _, in := range inputs {
				if got, err := g.Decode(in); err != nil || got != id {
					t.Errorf("seed %d: Decode(%q) = %d, %v; want %d", set.seed, in, got, err, id)
				}
			}
		}
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	for _, caseSensitive := range []bool{false, true} {
		for length := uint8(1); length <= 8; length++ {
			g, err := NewNumEncoder(length, 7, caseSensitive)
			if err != nil {
				t.Fatal(err)
			}
			last := uint64(1)
			base := uint64(32)
			if caseSensitive {
				base = 55
			}
			for range length {
				last *= base
			}
			last--
			for _, id := range []uint64{0, 1, last / 2, last} {
				code, err := g.Encode(id)
				if err != nil || len(code) != int(length) {
					t.Fatalf("length %d: Encode(%d) = %q, %v", length, id, code, err)
				}
				if got, err := g.Decode(code); err != nil || got != id {
					t.Errorf("length %d: Decode(%q) = %d, %v; want %d", length, code, got, err, id)
				}
			}
			if _, err := g.Encode(last + 1); err == nil {
				t.Errorf("length %d: Encode(%d) accepted", length, last+1)
			}
		}
	}
}

// A wrong code must not be another person's id.
func TestDecodeRejectsWhatEncodeNeverWrites(t *testing.T) {
	g, err := NewNumEncoder(6, 42, false)
	if err != nil {
		t.Fatal(err)
	}
	for name, code := range map[string]string{
		"wrong character": "Q4BF70",
		"short":           "Q4BF7",
		"long":            "Q4BF7QQ",
		"leading space":   " Q4BF7Q",
		"space inside":    "Q4B 7Q",
		"empty":           "",
		"not ASCII":       "Q4BF\u00e9",
	} {
		if id, err := g.Decode(code); err == nil || id != 0 {
			t.Errorf("%s: Decode(%q) = %d, %v; want 0 and an error", name, code, id, err)
		}
	}
}

func TestNewNumEncoderRejectsLengths(t *testing.T) {
	for _, c := range []struct {
		length        uint8
		caseSensitive bool
		ok            bool
	}{
		{0, false, false}, {0, true, false},
		{12, false, true}, {13, false, false}, // 32^13 > uint64
		{11, true, true}, {12, true, false}, // 55^12 > uint64
		{255, true, false},
	} {
		if _, err := NewNumEncoder(c.length, 42, c.caseSensitive); (err == nil) != c.ok {
			t.Errorf("NewNumEncoder(%d, 42, %v): err = %v", c.length, c.caseSensitive, err)
		}
	}
}

func TestSecretEmail(t *testing.T) {
	for in, want := range map[string]string{
		"":                  "",
		"not an address":    "not an address",
		"@x.com":            "***@x.com",
		"a@x.com":           "***@x.com",
		"ab@x.com":          "***@x.com",
		"abc@x.com":         "ab***@x.com",
		"david@example.com": "da***@example.com",
		"张伟@x.com":          "***@x.com",
		"张伟明@x.com":         "张伟***@x.com",
		"é1x@x.com":         "é1***@x.com",
	} {
		if got := SecretEmail(in); got != want {
			t.Errorf("SecretEmail(%q) = %q; want %q", in, got, want)
		}
	}
}

// The next four write only an image's header: a few bytes that claim any size.
func pngHeader(w, h int) []byte {
	ihdr := binary.BigEndian.AppendUint32([]byte("IHDR"), uint32(w))
	ihdr = binary.BigEndian.AppendUint32(ihdr, uint32(h))
	ihdr = append(ihdr, 8, 6, 0, 0, 0) // 8 bit RGBA
	b := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\x0d"), ihdr...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
}

func jpegHeader(w, h int) []byte {
	b := []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00") // SOI, JFIF
	b = append(b, 0xff, 0xc0, 0, 11, 8)                                                 // SOF0, 8 bit
	b = binary.BigEndian.AppendUint16(b, uint16(h))
	b = binary.BigEndian.AppendUint16(b, uint16(w))
	return append(b, 1, 1, 0x11, 0) // one component
}

func webpFile(chunk string, data []byte) []byte {
	b := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(12+len(data)))
	b = binary.LittleEndian.AppendUint32(append(b, "WEBP"+chunk...), uint32(len(data)))
	return append(b, data...)
}

func webpLossless(w, h int) []byte {
	bits := uint32(w-1) | uint32(h-1)<<14
	return webpFile("VP8L", append(binary.LittleEndian.AppendUint32([]byte{0x2f}, bits), 0))
}

func webpLossy(w, h int) []byte {
	data := []byte{0x10, 0, 0, 0x9d, 0x01, 0x2a} // key frame, start code
	data = binary.LittleEndian.AppendUint16(data, uint16(w))
	return webpFile("VP8 ", binary.LittleEndian.AppendUint16(data, uint16(h)))
}

func webpExtended(w, h int) []byte {
	data := make([]byte, 10)
	for i := range 3 {
		data[4+i] = byte((w - 1) >> (8 * i))
		data[7+i] = byte((h - 1) >> (8 * i))
	}
	return webpFile("VP8X", data)
}

func TestImageToJpegRefusesHugeImages(t *testing.T) {
	for name, file := range map[string][]byte{
		"png":                pngHeader(8001, 5000),
		"png 2^32 pixels":    pngHeader(65536, 65536),
		"jpeg":               jpegHeader(8001, 5000),
		"jpeg largest":       jpegHeader(65535, 65535),
		"webp lossless":      webpLossless(16384, 16384),
		"webp lossy":         webpLossy(16383, 16383),
		"webp extended":      webpExtended(8001, 5000),
		"webp extended 2^30": webpExtended(32768, 32768),
	} {
		_, err := ImageToJpeg(context.Background(), file)
		if err == nil || !strings.Contains(err.Error(), "megapixels") {
			t.Errorf("%s (%d bytes): err = %v; want the pixel limit", name, len(file), err)
		}
	}
	// 40 megapixels is still allowed, and a JPEG is returned as it is.
	file := jpegHeader(8000, 5000)
	if out, err := ImageToJpeg(context.Background(), file); err != nil || !bytes.Equal(out, file) {
		t.Errorf("40 megapixel jpeg: %d bytes, %v", len(out), err)
	}
}

func TestImageToJpegPaintsTransparencyWhite(t *testing.T) {
	transparent := new(bytes.Buffer)
	if err := png.Encode(transparent, image.NewNRGBA(image.Rect(0, 0, 8, 8))); err != nil {
		t.Fatal(err)
	}
	// A 1x1 transparent lossless WebP; Go has no WebP encoder.
	webp, err := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	if err != nil {
		t.Fatal(err)
	}
	for name, file := range map[string][]byte{"png": transparent.Bytes(), "webp": webp} {
		out, err := ImageToJpeg(context.Background(), file)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		img, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := color.GrayModel.Convert(img.At(0, 0)).(color.Gray).Y; got < 250 {
			t.Errorf("%s: a transparent pixel has brightness %d; want white", name, got)
		}
	}
}

func TestImageToJpegRejectsOtherTypes(t *testing.T) {
	if _, err := ImageToJpeg(context.Background(), []byte("GIF89a")); err == nil {
		t.Error("gif accepted")
	}
}

func TestDbErrors(t *testing.T) {
	for _, err := range []error{gorm.ErrDuplicatedKey, fmt.Errorf("create: %w", &mysql.MySQLError{Number: 1062})} {
		if !DbIsDuplicatedErr(err) {
			t.Errorf("DbIsDuplicatedErr(%v) = false", err)
		}
	}
	for _, err := range []error{nil, errors.New("other"), &mysql.MySQLError{Number: 1045}} {
		if DbIsDuplicatedErr(err) {
			t.Errorf("DbIsDuplicatedErr(%v) = true", err)
		}
	}
	if !DbIsNotFoundErr(fmt.Errorf("first: %w", gorm.ErrRecordNotFound)) || DbIsNotFoundErr(errors.New("other")) {
		t.Error("DbIsNotFoundErr")
	}
}
