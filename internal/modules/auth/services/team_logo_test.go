package services

import (
	"bytes"
	"context"
	"github.com/kkz6/launch-go/internal/modules/auth/dto"
	"github.com/kkz6/launch-go/internal/modules/auth/models"
	fiberutil "github.com/kkz6/launch-go/internal/pkg/fiber"
	"github.com/stretchr/testify/require"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math/rand"
	"testing"
)

func logoPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 200, A: 255})
		}
	}
	var data bytes.Buffer
	require.NoError(t, png.Encode(&data, img))
	return data.Bytes()
}

func TestOrganisationLogoStorageBoundForIncompressibleRGBA(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 128, 128))
	random := rand.New(rand.NewSource(1))
	_, err := random.Read(img.Pix)
	require.NoError(t, err)
	var input bytes.Buffer
	require.NoError(t, png.Encode(&input, img))
	thumbnail, err := normalizedLogo(input.Bytes())
	require.NoError(t, err)
	require.Less(t, len(thumbnail), 96*1024)
	decoded, err := png.Decode(bytes.NewReader(thumbnail))
	require.NoError(t, err)
	require.Equal(t, img.Bounds(), decoded.Bounds())
}

func TestOrganisationLogoNormalization(t *testing.T) {
	for _, size := range [][2]int{{640, 320}, {320, 640}, {16, 16}, {4096, 1}} {
		data, err := normalizedLogo(logoPNG(t, size[0], size[1]))
		require.NoError(t, err)
		cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
		require.NoError(t, err)
		require.Equal(t, "png", format)
		require.LessOrEqual(t, cfg.Width, 128)
		require.LessOrEqual(t, cfg.Height, 128)
		require.LessOrEqual(t, len(data), 96*1024)
	}
	var jpg bytes.Buffer
	require.NoError(t, jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 32, 32)), nil))
	_, err := normalizedLogo(jpg.Bytes())
	require.NoError(t, err)
	for _, raw := range [][]byte{{}, []byte("<svg></svg>"), []byte("not-an-image"), bytes.Repeat([]byte{1}, MaxOrganisationLogoBytes+1), logoPNG(t, 4097, 1)} {
		_, err := normalizedLogo(raw)
		require.Error(t, err)
	}
	valid := logoPNG(t, 32, 32)
	_, err = normalizedLogo(valid[:len(valid)/2])
	require.Error(t, err)
}

func TestOrganisationLogoPersistenceAndOwnership(t *testing.T) {
	db := newTeamServiceTestDB(t)
	svc, source, _ := seedTeamDeletion(t, db)
	ctx := context.Background()
	raw := logoPNG(t, 240, 120)
	_, err := svc.SetLogo(ctx, "other", source.ID, raw)
	require.True(t, fiberutil.IsForbidden(err))
	_, err = svc.SetLogo(ctx, "owner", "missing", raw)
	require.True(t, fiberutil.IsNotFound(err))
	updated, err := svc.SetLogo(ctx, "owner", source.ID, raw)
	require.NoError(t, err)
	require.NotEmpty(t, updated.LogoData)
	require.Contains(t, updated.ImageURL(), "data:image/png;base64,")
	require.True(t, dto.ToTeamResponse(*updated).HasLogo)
	savedLogo := append([]byte(nil), updated.LogoData...)
	_, err = svc.SetLogo(ctx, "owner", source.ID, []byte("corrupt"))
	require.Error(t, err)
	var saved models.Team
	require.NoError(t, db.First(&saved, "id = ?", source.ID).Error)
	require.Equal(t, savedLogo, saved.LogoData)
	_, err = svc.UpdateTeam(ctx, "owner", source.ID, &dto.UpdateTeamRequest{Name: "Renamed"})
	require.NoError(t, err)
	require.NoError(t, db.First(&saved, "id = ?", source.ID).Error)
	require.Equal(t, savedLogo, saved.LogoData)
	removed, err := svc.SetLogo(ctx, "owner", source.ID, nil)
	require.NoError(t, err)
	require.Empty(t, removed.LogoData)
	require.False(t, dto.ToTeamResponse(*removed).HasLogo)
	saved = models.Team{}
	require.NoError(t, db.First(&saved, "id = ?", source.ID).Error)
	require.Empty(t, saved.LogoData)
	require.Nil(t, saved.ImagePath)
	require.Equal(t, "Renamed", saved.Name)
}

func TestCreateOrganisationCannotCreatePersonalWorkspace(t *testing.T) {
	db := newTeamServiceTestDB(t)
	svc, _, _ := seedTeamDeletion(t, db)
	_, err := svc.CreateTeam(context.Background(), "owner", &dto.CreateTeamRequest{Name: "Extra", PersonalTeam: true})
	require.Error(t, err)
	var count int64
	require.NoError(t, db.Model(&models.Team{}).Where("name = ?", "Extra").Count(&count).Error)
	require.Zero(t, count)
}
