package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"

	aliyunoss "github.com/aliyun/alibabacloud-oss-go-sdk-v2/oss"
	xwebp "golang.org/x/image/webp"
)

func requiresSynchronousCatalogImageValidation(source string) bool {
	source = strings.ToLower(strings.TrimSpace(source))
	switch source {
	case "minecraft_skin", "minecraft-skin", "minecraft_cape", "minecraft-cape", "avatar", "profile_background", "profile-background", "community_cover":
		return true
	}
	for _, prefix := range []string{"mod_gallery:", "mod_icon:", "modpack_gallery:", "modpack_icon:", "simple_project_gallery:", "simple_project_icon:"} {
		if strings.HasPrefix(source, prefix) && len(source) > len(prefix) {
			return true
		}
	}
	return strings.HasPrefix(source, "mod_resource:") ||
		strings.HasPrefix(source, "recipe_gui:") ||
		strings.HasPrefix(source, "catalog_resource:") ||
		strings.HasPrefix(source, "catalog_recipe:") ||
		strings.HasPrefix(source, "blueprint_cover:") ||
		strings.HasPrefix(source, "creator_avatar:")
}

func webTextureKind(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "minecraft_skin", "minecraft-skin":
		return "skin"
	case "minecraft_cape", "minecraft-cape":
		return "cape"
	}
	return ""
}

func synchronousRasterLimit(source string) int64 {
	if webTextureKind(source) != "" {
		return maxMinecraftTextureUploadBytes
	}
	return maximumSynchronousRasterBytes
}

const maximumSynchronousRasterBytes = int64(16 << 20)

func readOSSUploadedRaster(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string, expectedSize int64, expectedSHA256 string) ([]byte, error) {
	return readBoundedOSSRaster(ctx, client, cfg, objectKey, expectedSize, expectedSHA256, maximumSynchronousRasterBytes)
}

func readBoundedOSSRaster(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey string, expectedSize int64, expectedSHA256 string, limit int64) ([]byte, error) {
	if expectedSize <= 0 || expectedSize > limit {
		return nil, errors.New("resource image exceeds the upload limit")
	}
	var observed int64
	defer func() { recordOSSRead(ctx, expectedSize, observed, observed != expectedSize) }()
	result, err := client.GetObject(ctx, &aliyunoss.GetObjectRequest{
		Bucket: aliyunoss.Ptr(cfg.Bucket),
		Key:    aliyunoss.Ptr(objectKey),
	})
	if err != nil {
		return nil, fmt.Errorf("read uploaded image: %w", err)
	}
	defer result.Body.Close()
	data, err := io.ReadAll(io.LimitReader(result.Body, expectedSize+1))
	observed = int64(len(data))
	if err != nil {
		return nil, fmt.Errorf("read uploaded image body: %w", err)
	}
	if int64(len(data)) != expectedSize {
		return nil, errors.New("uploaded image size mismatch")
	}
	if expectedSHA256 != "" {
		digest := sha256.Sum256(data)
		if hex.EncodeToString(digest[:]) != expectedSHA256 {
			return nil, errOSSByteMismatch
		}
	}
	return data, nil
}

func validateOSSUploadedRaster(ctx context.Context, client *aliyunoss.Client, cfg ossConfigPayload, objectKey, declaredContentType string, expectedSize int64, expectedSHA256, source string) error {
	data, err := readOSSUploadedRaster(ctx, client, cfg, objectKey, expectedSize, expectedSHA256)
	if err != nil {
		return err
	}
	if _, err = validateRasterImageBytes(data, declaredContentType); err != nil {
		return err
	}
	return validateModResourceImageSpec(data, declaredContentType, source)
}

const maxModResourceRenderEdge = 1024

func validateModResourceImageSpec(data []byte, declaredContentType, source string) error {
	source = strings.ToLower(strings.TrimSpace(source))
	if !strings.HasPrefix(source, "mod_resource:") {
		return nil
	}
	parsed, ok := parseModResourceUploadSource(source)
	if !ok {
		return errors.New("invalid mod image source")
	}
	if parsed.variant == "icon" {
		return nil
	} // generic catalog art cannot be bound to a sized slot
	expectedWidth, expectedHeight := parsed.edge, parsed.edge
	renderImage := parsed.variant == modRender
	config, err := validateModResourcePNGConfig(data, declaredContentType)
	if err != nil {
		return err
	}
	if renderImage {
		if max(config.Width, config.Height) > maxModResourceRenderEdge {
			return fmt.Errorf("mod resource rendered image longest edge must not exceed %dpx", maxModResourceRenderEdge)
		}
		return nil
	}
	if config.Width != expectedWidth || config.Height != expectedHeight {
		return fmt.Errorf("mod resource image must be %dx%d PNG", expectedWidth, expectedHeight)
	}
	return nil
}

func validateModResourcePNGConfig(data []byte, declaredContentType string) (image.Config, error) {
	if normalizeRasterContentType(declaredContentType) != "image/png" {
		return image.Config{}, errors.New("mod resource images must use PNG")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" || config.Width <= 0 || config.Height <= 0 {
		return image.Config{}, errors.New("mod resource image must be a valid PNG")
	}
	// PNG color types 4 and 6 have an alpha channel. Indexed PNG may carry
	// transparency through a validated tRNS chunk.
	if !pngSupportsTransparency(data) {
		return image.Config{}, errors.New("mod resource PNG must support a transparent background")
	}
	return config, nil
}

func pngSupportsTransparency(data []byte) bool {
	if len(data) < 33 || !bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n")) {
		return false
	}
	colorType := data[25]
	transparent := colorType == 4 || colorType == 6
	seenImageData, paletteSize := false, 0
	for offset := 8; offset < len(data); {
		if len(data)-offset < 12 {
			return false
		}
		length := uint64(binary.BigEndian.Uint32(data[offset : offset+4]))
		end := uint64(offset) + 12 + length
		if end > uint64(len(data)) {
			return false
		}
		kind := string(data[offset+4 : offset+8])
		payload := data[offset+8 : int(end)-4]
		if crc32.ChecksumIEEE(data[offset+4:int(end)-4]) != binary.BigEndian.Uint32(data[int(end)-4:int(end)]) {
			return false
		}
		switch kind {
		case "PLTE":
			paletteSize = len(payload) / 3
		case "IDAT":
			seenImageData = true
		case "tRNS":
			if seenImageData {
				return false
			}
			switch colorType {
			case 0:
				transparent = len(payload) == 2
			case 2:
				transparent = len(payload) == 6
			case 3:
				transparent = len(payload) > 0 && len(payload) <= paletteSize
			default:
				return false
			}
			if !transparent {
				return false
			}
		case "IEND":
			return transparent && seenImageData && len(payload) == 0 && int(end) == len(data)
		}
		offset = int(end)
	}
	return false
}

func webPDimensions(data []byte) (int, int, bool) {
	if len(data) < 20 || !bytes.Equal(data[:4], []byte("RIFF")) || !bytes.Equal(data[8:12], []byte("WEBP")) {
		return 0, 0, false
	}
	// RIFF size is the number of bytes after the first eight bytes. Requiring
	// an exact match rejects both truncated files and data hidden after the
	// declared container.
	if uint64(binary.LittleEndian.Uint32(data[4:8]))+8 != uint64(len(data)) {
		return 0, 0, false
	}
	width, height := 0, 0
	canvasWidth, canvasHeight := 0, 0
	foundCanvasHeader := false
	foundImageData := false
	for offset := 12; offset < len(data); {
		if len(data)-offset < 8 {
			return 0, 0, false
		}
		chunkType := string(data[offset : offset+4])
		chunkSize := uint64(binary.LittleEndian.Uint32(data[offset+4 : offset+8]))
		payloadStart := uint64(offset + 8)
		payloadEnd := payloadStart + chunkSize
		paddedEnd := payloadEnd + chunkSize%2
		if payloadEnd < payloadStart || paddedEnd > uint64(len(data)) {
			return 0, 0, false
		}
		if chunkSize%2 != 0 && data[int(payloadEnd)] != 0 {
			return 0, 0, false
		}
		payload := data[int(payloadStart):int(payloadEnd)]
		switch chunkType {
		case "VP8X":
			// VP8X only describes the extended canvas. It is not image data
			// by itself and must be followed by a complete VP8/VP8L payload.
			if foundCanvasHeader || foundImageData || len(payload) != 10 {
				return 0, 0, false
			}
			canvasWidth = 1 + int(payload[4]) + int(payload[5])<<8 + int(payload[6])<<16
			canvasHeight = 1 + int(payload[7]) + int(payload[8])<<8 + int(payload[9])<<16
			foundCanvasHeader = true
		case "VP8L":
			if foundImageData || len(payload) < 10 || payload[0] != 0x2f {
				return 0, 0, false
			}
			width = 1 + ((int(payload[1]) | int(payload[2])<<8) & 0x3fff)
			height = 1 + ((int(payload[2])>>6 | int(payload[3])<<2 | int(payload[4])<<10) & 0x3fff)
			foundImageData = true
		case "VP8 ":
			if foundImageData || len(payload) < 11 || !bytes.Equal(payload[3:6], []byte{0x9d, 0x01, 0x2a}) {
				return 0, 0, false
			}
			frameTag := uint32(payload[0]) | uint32(payload[1])<<8 | uint32(payload[2])<<16
			firstPartitionSize := int(frameTag >> 5)
			if frameTag&1 != 0 || (frameTag>>1)&7 > 3 || (frameTag>>4)&1 == 0 ||
				firstPartitionSize <= 0 || 10+firstPartitionSize > len(payload) {
				return 0, 0, false
			}
			width = (int(payload[6]) | int(payload[7])<<8) & 0x3fff
			height = (int(payload[8]) | int(payload[9])<<8) & 0x3fff
			foundImageData = true
		case "ANIM", "ANMF":
			// Animated WebP needs frame-by-frame compressed-stream validation
			// that the standard library does not provide. Reject it instead of
			// treating a syntactically complete RIFF as a decoded image.
			return 0, 0, false
		}
		offset = int(paddedEnd)
	}
	if !foundImageData || width <= 0 || height <= 0 {
		return 0, 0, false
	}
	if foundCanvasHeader {
		if canvasWidth <= 0 || canvasHeight <= 0 || canvasWidth != width || canvasHeight != height {
			return 0, 0, false
		}
		width, height = canvasWidth, canvasHeight
	}
	return width, height, true
}

const (
	maxValidatedRasterPixels   = int64(8_388_608)
	maxValidatedGIFFrames      = 120
	maxValidatedGIFTotalPixels = int64(24_000_000)
	maxValidatedGIFDuration    = 30 * time.Second
	gifGraphicControlExtension = 0xf9
	gifExtensionIntroducer     = 0x21
	gifImageDescriptor         = 0x2c
	gifTrailer                 = 0x3b
)

type gifAnimationFacts struct {
	width, height  int
	frames         int
	totalPixels    int64
	durationIn10MS int64
}

func decodeGIFAnimationWithBudget(data []byte, maxFrames int, maxTotalPixels int64, maxDuration time.Duration) (*gif.GIF, error) {
	facts, err := inspectGIFAnimationBudget(data, maxFrames, maxTotalPixels, maxDuration)
	if err != nil {
		return nil, err
	}
	release, e := reserveRaster(context.Background(), facts.width, facts.height, facts.totalPixels)
	if e != nil {
		return nil, e
	}
	defer release()
	animation, err := gif.DecodeAll(bytes.NewReader(data))
	if err != nil || len(animation.Image) != facts.frames || len(animation.Delay) != facts.frames ||
		animation.Config.Width != facts.width || animation.Config.Height != facts.height {
		return nil, errors.New("GIF animation is invalid or truncated")
	}
	var decodedPixels, decodedDuration int64
	for index, frame := range animation.Image {
		bounds := frame.Bounds()
		if bounds.Dx() <= 0 || bounds.Dy() <= 0 || bounds.Min.X < 0 || bounds.Min.Y < 0 ||
			bounds.Max.X > facts.width || bounds.Max.Y > facts.height {
			return nil, errors.New("GIF frame bounds are invalid")
		}
		pixels := int64(bounds.Dx()) * int64(bounds.Dy())
		if pixels <= 0 || decodedPixels > maxTotalPixels-pixels {
			return nil, errors.New("GIF decoded pixel budget exceeded")
		}
		decodedPixels += pixels
		if animation.Delay[index] < 0 || decodedDuration > int64(maxDuration/(10*time.Millisecond))-int64(animation.Delay[index]) {
			return nil, errors.New("GIF animation duration exceeded")
		}
		decodedDuration += int64(animation.Delay[index])
	}
	if decodedPixels != facts.totalPixels || decodedDuration > facts.durationIn10MS {
		return nil, errors.New("GIF animation metadata is inconsistent")
	}
	return animation, nil
}

func inspectGIFAnimationBudget(data []byte, maxFrames int, maxTotalPixels int64, maxDuration time.Duration) (gifAnimationFacts, error) {
	var facts gifAnimationFacts
	if maxFrames <= 0 || maxTotalPixels <= 0 || maxDuration <= 0 || len(data) < 13 ||
		(!bytes.Equal(data[:6], []byte("GIF87a")) && !bytes.Equal(data[:6], []byte("GIF89a"))) {
		return facts, errors.New("GIF header or safety budget is invalid")
	}
	facts.width = int(binary.LittleEndian.Uint16(data[6:8]))
	facts.height = int(binary.LittleEndian.Uint16(data[8:10]))
	if facts.width <= 0 || facts.height <= 0 {
		return facts, errors.New("GIF logical screen is invalid")
	}
	offset := 13
	if data[10]&0x80 != 0 {
		colorTableBytes := 3 * (1 << ((data[10] & 0x07) + 1))
		if colorTableBytes > len(data)-offset {
			return facts, errors.New("GIF global color table is truncated")
		}
		offset += colorTableBytes
	}
	maxDurationIn10MS := int64(maxDuration / (10 * time.Millisecond))
	for offset < len(data) {
		blockType := data[offset]
		offset++
		switch blockType {
		case gifTrailer:
			if offset != len(data) || facts.frames == 0 {
				return facts, errors.New("GIF trailer or frame count is invalid")
			}
			return facts, nil
		case gifExtensionIntroducer:
			if offset >= len(data) {
				return facts, errors.New("GIF extension is truncated")
			}
			label := data[offset]
			offset++
			if label == gifGraphicControlExtension {
				if len(data)-offset < 6 || data[offset] != 4 || data[offset+5] != 0 {
					return facts, errors.New("GIF graphic control extension is invalid")
				}
				delay := int64(binary.LittleEndian.Uint16(data[offset+2 : offset+4]))
				if delay > maxDurationIn10MS-facts.durationIn10MS {
					return facts, errors.New("GIF animation duration exceeded")
				}
				facts.durationIn10MS += delay
				offset += 6
				continue
			}
			var skipErr error
			offset, skipErr = skipGIFDataSubBlocks(data, offset)
			if skipErr != nil {
				return facts, skipErr
			}
		case gifImageDescriptor:
			if len(data)-offset < 9 {
				return facts, errors.New("GIF image descriptor is truncated")
			}
			left := int(binary.LittleEndian.Uint16(data[offset : offset+2]))
			top := int(binary.LittleEndian.Uint16(data[offset+2 : offset+4]))
			width := int(binary.LittleEndian.Uint16(data[offset+4 : offset+6]))
			height := int(binary.LittleEndian.Uint16(data[offset+6 : offset+8]))
			packed := data[offset+8]
			offset += 9
			if width <= 0 || height <= 0 || left > facts.width-width || top > facts.height-height {
				return facts, errors.New("GIF frame dimensions are invalid")
			}
			pixels := int64(width) * int64(height)
			if facts.frames >= maxFrames {
				return facts, errors.New("GIF frame budget exceeded")
			}
			if pixels <= 0 || facts.totalPixels > maxTotalPixels-pixels {
				return facts, errors.New("GIF decoded pixel budget exceeded")
			}
			facts.frames++
			facts.totalPixels += pixels
			if packed&0x80 != 0 {
				colorTableBytes := 3 * (1 << ((packed & 0x07) + 1))
				if colorTableBytes > len(data)-offset {
					return facts, errors.New("GIF local color table is truncated")
				}
				offset += colorTableBytes
			}
			if offset >= len(data) || data[offset] < 2 || data[offset] > 8 {
				return facts, errors.New("GIF LZW code size is invalid")
			}
			offset++
			var skipErr error
			offset, skipErr = skipGIFDataSubBlocks(data, offset)
			if skipErr != nil {
				return facts, skipErr
			}
		default:
			return facts, errors.New("GIF contains an unknown block")
		}
	}
	return facts, errors.New("GIF is missing its trailer")
}

func skipGIFDataSubBlocks(data []byte, offset int) (int, error) {
	for {
		if offset >= len(data) {
			return offset, errors.New("GIF data sub-block is truncated")
		}
		size := int(data[offset])
		offset++
		if size == 0 {
			return offset, nil
		}
		if size > len(data)-offset {
			return offset, errors.New("GIF data sub-block exceeds the file")
		}
		offset += size
	}
}

func decodeBoundedStaticRaster(data []byte, contentType string, edge int) (image.Image, error) {
	declared := normalizeRasterContentType(contentType)
	if (declared != "image/png" && declared != "image/webp") || normalizeRasterContentType(http.DetectContentType(data)) != declared {
		return nil, errors.New("static image type mismatch")
	}
	decodeConfig, decode := png.DecodeConfig, png.Decode
	if declared == "image/webp" {
		decodeConfig, decode = xwebp.DecodeConfig, xwebp.Decode
	} else if err := validateStaticPNG(data); err != nil {
		return nil, err
	}
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > maxValidatedRasterPixels || (edge > 0 && max(cfg.Width, cfg.Height) > edge) {
		return nil, errors.New("invalid or oversized static image")
	}
	if declared == "image/webp" {
		width, height, ok := webPDimensions(data)
		if !ok || width != cfg.Width || height != cfg.Height {
			return nil, errors.New("invalid WebP dimensions")
		}
	}
	release, e := reserveRaster(context.Background(), cfg.Width, cfg.Height, 0)
	if e != nil {
		return nil, e
	}
	defer release()
	decoded, err := decode(bytes.NewReader(data))
	if err != nil || decoded.Bounds().Dx() != cfg.Width || decoded.Bounds().Dy() != cfg.Height {
		return nil, errors.New("invalid or truncated static image")
	}
	return decoded, nil
}

func validateRasterImageBytes(data []byte, declaredContentType string) (string, error) {
	if len(data) == 0 {
		return "", errors.New("empty raster image")
	}
	declared := normalizeRasterContentType(declaredContentType)
	detected := normalizeRasterContentType(http.DetectContentType(data))
	if !supportedRasterContentType(declared) {
		return "", errors.New("unsupported resource image content type")
	}
	if detected != declared {
		return "", fmt.Errorf("resource image type mismatch: declared %s, detected %s", declared, detected)
	}
	if declared == "image/webp" || declared == "image/png" {
		_, err := decodeBoundedStaticRaster(data, declared, 0)
		if err != nil {
			return "", err
		}
		return declared, nil
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || normalizeRasterContentType("image/"+format) != declared || config.Width <= 0 || config.Height <= 0 {
		return "", errors.New("invalid raster image")
	}
	if int64(config.Width)*int64(config.Height) > maxValidatedRasterPixels {
		return "", errors.New("resource image dimensions are too large")
	}
	switch declared {
	case "image/jpeg":
		if !exactJPEG(data) {
			return "", errors.New("invalid JPEG trailer")
		}
		release, e := reserveRaster(context.Background(), config.Width, config.Height, 0)
		if e != nil {
			return "", e
		}
		defer release()
		reader := bytes.NewReader(data)
		_, err = jpeg.Decode(reader)
		if reader.Len() != 0 {
			return "", errors.New("trailing JPEG data")
		}
	case "image/gif":
		_, err = decodeGIFAnimationWithBudget(data, maxValidatedGIFFrames, maxValidatedGIFTotalPixels, maxValidatedGIFDuration)
	}
	if err != nil {
		return "", errors.New("invalid or truncated raster image")
	}
	return declared, nil
}

func normalizeRasterContentType(value string) string {
	value = strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	switch value {
	case "image/apng":
		return "image/png"
	case "image/jpg":
		return "image/jpeg"
	default:
		return value
	}
}

func supportedRasterContentType(value string) bool {
	switch normalizeRasterContentType(value) {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func validateStaticPNG(data []byte) error {
	for i := 8; i+12 <= len(data); {
		n := int64(binary.BigEndian.Uint32(data[i:]))
		if n > int64(len(data)-i-12) {
			break
		}
		next := i + 12 + int(n)
		if crc32.ChecksumIEEE(data[i+4:next-4]) != binary.BigEndian.Uint32(data[next-4:next]) {
			break
		}
		switch string(data[i+4 : i+8]) {
		case "acTL", "fcTL", "fdAT":
			return errors.New("animated PNG is not allowed")
		case "IEND":
			if n == 0 && next == len(data) {
				return nil
			}
			return errors.New("invalid PNG trailer")
		}
		i = next
	}
	return errors.New("invalid PNG container")
}

// Article uploads require the normal moderation decision even when their
// raster decoder succeeds. Non-image attachments do not get publication proof.
func articleRaster(source, contentType string) bool {
	if !safeRasterContentType(contentType) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "markdown", "comment", "project_intro", "projectintro", "community", "community_post", "community_image", "community_post_image":
		return true
	}
	_, _, ok := parseModTextUploadSource(source)
	return ok
}
func inspectUploadImage(req ossCompleteUploadRequest) bool {
	return requiresSynchronousCatalogImageValidation(req.Source) || req.scope == "user" && articleRaster(req.Source, req.ContentType) || shouldPersistMarkdownImageAsWebP(req.OriginalName, req.ContentType, req.Source, req.Category)
}
