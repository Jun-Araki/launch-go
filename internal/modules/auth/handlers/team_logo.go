package handlers

import (
	"github.com/gofiber/fiber/v2"
	"github.com/kkz6/launch-go/internal/modules/auth/dto"
	"github.com/kkz6/launch-go/internal/modules/auth/services"
	fiberctx "github.com/kkz6/launch-go/internal/pkg/fiber"
	"io"
)

func (h *TeamHandler) UploadLogo(c *fiber.Ctx) error {
	userID, err := fiberctx.MustGetUserID(c)
	if err != nil {
		return err
	}
	teamID, err := fiberctx.GetTeamIDParam(c)
	if err != nil {
		return err
	}
	file, err := c.FormFile("logo")
	if err != nil {
		return fiberctx.Validation("Choose a PNG or JPEG image")
	}
	if file.Size <= 0 || file.Size > services.MaxOrganisationLogoBytes {
		return fiberctx.Validation("Choose a PNG or JPEG image up to 2 MB")
	}
	stream, err := file.Open()
	if err != nil {
		return err
	}
	defer stream.Close()
	raw, err := io.ReadAll(io.LimitReader(stream, services.MaxOrganisationLogoBytes+1))
	if err != nil {
		return err
	}
	team, err := h.Service().Team.SetLogo(c.UserContext(), userID, teamID, raw)
	if err != nil {
		return fiberctx.HandleError(c, err)
	}
	return fiberctx.OK(c, "Organisation logo updated", dto.ToTeamResponseForUser(*team, userID))
}

func (h *TeamHandler) RemoveLogo(c *fiber.Ctx) error {
	userID, err := fiberctx.MustGetUserID(c)
	if err != nil {
		return err
	}
	teamID, err := fiberctx.GetTeamIDParam(c)
	if err != nil {
		return err
	}
	team, err := h.Service().Team.SetLogo(c.UserContext(), userID, teamID, nil)
	if err != nil {
		return fiberctx.HandleError(c, err)
	}
	return fiberctx.OK(c, "Organisation logo removed", dto.ToTeamResponseForUser(*team, userID))
}
