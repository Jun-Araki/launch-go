package services

import (
	"bytes"
	"context"
	"image"
	"image/color"
	_ "image/jpeg" // Register JPEG decoding for uploaded organisation logos.
	"image/png"

	"github.com/kkz6/launch-go/internal/modules/auth/models"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/kkz6/launch-go/internal/pkg/launch/activity"
)

const MaxOrganisationLogoBytes = 2 * 1024 * 1024
const maxLogoDimension = 4096
const logoThumbnailDimension = 128

// normalizedLogo decodes actual image bytes (never trusting names or MIME headers),
// limits allocation before decoding, strips metadata and produces a small PNG.
func normalizedLogo(raw []byte) ([]byte, error) {
	if len(raw) == 0 || len(raw) > MaxOrganisationLogoBytes {
		return nil, fiberutil.Validation("Choose a PNG or JPEG image up to 2 MB")
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || (format != "png" && format != "jpeg") {
		return nil, fiberutil.Validation("Choose a valid PNG or JPEG image")
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxLogoDimension || cfg.Height > maxLogoDimension || int64(cfg.Width)*int64(cfg.Height) > 12000000 {
		return nil, fiberutil.Validation("Logo dimensions must be at most 4096 pixels and 12 megapixels")
	}
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fiberutil.Validation("Choose a valid PNG or JPEG image")
	}
	width, height := cfg.Width, cfg.Height
	if width > logoThumbnailDimension || height > logoThumbnailDimension {
		if width >= height {
			height = max(1, height*logoThumbnailDimension/width)
			width = logoThumbnailDimension
		} else {
			width = max(1, width*logoThumbnailDimension/height)
			height = logoThumbnailDimension
		}
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, height))
	// Box averaging preserves thin edges better than nearest-neighbour reduction.
	bounds := src.Bounds()
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			x0, x1 := x*cfg.Width/width, (x+1)*cfg.Width/width
			y0, y1 := y*cfg.Height/height, (y+1)*cfg.Height/height
			var r, g, b, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					pr, pg, pb, pa := src.At(bounds.Min.X+sx, bounds.Min.Y+sy).RGBA()
					r += uint64(pr)
					g += uint64(pg)
					b += uint64(pb)
					a += uint64(pa)
					n++
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / n >> 8), uint8(g / n >> 8), uint8(b / n >> 8), uint8(a / n >> 8)})
		}
	}
	var out bytes.Buffer
	// A non-empty RGBA image and bytes.Buffer cannot fail PNG encoding. At
	// most 128x128 RGBA pixels plus PNG/zlib framing stay below 96 KiB even
	// without compression, so the thumbnail also has a fixed storage bound.
	_ = png.Encode(&out, dst)
	return out.Bytes(), nil
}

func (s *TeamService) SetLogo(ctx context.Context, userID, teamID string, raw []byte) (*models.Team, error) {
	team, err := s.repos.Team().FindByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if team == nil {
		return nil, fiberutil.NotFound()
	}
	if team.UserID != userID {
		return nil, fiberutil.Forbidden()
	}
	// nil means removal; an uploaded empty image remains invalid.
	var logo []byte
	if raw != nil {
		logo, err = normalizedLogo(raw)
		if err != nil {
			return nil, err
		}
	}
	// Partial update avoids a concurrent rename being overwritten by an upload.
	if err = s.repos.DB().WithContext(ctx).Model(&models.Team{}).Where("id = ? AND user_id = ?", teamID, userID).Updates(map[string]interface{}{"logo_data": logo, "image_path": nil}).Error; err != nil {
		return nil, err
	}
	team, err = s.repos.Team().FindByID(ctx, teamID)
	if err != nil {
		return nil, err
	}
	if team == nil {
		return nil, fiberutil.NotFound()
	}
	if team.UserID != userID {
		return nil, fiberutil.Forbidden()
	}
	activity.RecordWithLog(ctx, "auth", "updated", userID, team, "Organisation logo was updated")
	return team, nil
}
