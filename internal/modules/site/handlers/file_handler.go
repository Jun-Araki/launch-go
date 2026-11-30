package handlers

import (
	"github.com/gofiber/fiber/v2"

	"github.com/kkz6/launch-go/internal/modules/site/services"
	"github.com/kkz6/launch-go/internal/modules/site/support"
	fiberctx "github.com/kkz6/launch-go/internal/pkg/fiber"
)

// FileHandler handles file management HTTP requests
type FileHandler struct {
	service *services.FileService
}

// NewFileHandler creates a new FileHandler instance
func NewFileHandler(service *services.FileService) *FileHandler {
	return &FileHandler{service: service}
}

// ListFiles returns the list of editable files for a site
func (h *FileHandler) ListFiles(c *fiber.Ctx) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(c)
	if err != nil {
		return err
	}

	files, err := h.service.ListFiles(c.Context(), serverID, siteID)
	if err != nil {
		return fiberctx.HandleError(c, err)
	}

	return fiberctx.OK(c, "Files retrieved", files)
}

// ListLogs returns the list of log files for a site
func (h *FileHandler) ListLogs(c *fiber.Ctx) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(c)
	if err != nil {
		return err
	}

	logs, err := h.service.ListLogFiles(c.Context(), serverID, siteID)
	if err != nil {
		return fiberctx.HandleError(c, err)
	}

	return fiberctx.OK(c, "Logs retrieved", logs)
}

func (h *FileHandler) ReadLaravelLog(r *fiberctx.Request) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(r.Ctx)
	if err != nil {
		return err
	}

	r.Set(fiber.HeaderCacheControl, "no-store")
	page, err := h.service.ReadLaravelLog(r.Context(), r.TeamID, serverID, siteID, r.Query("file"), r.Query("cursor"), r.Query("revision"))
	if err != nil {
		return fiberctx.HandleError(r.Ctx, err)
	}
	return fiberctx.OK(r.Ctx, "Logs retrieved", page)
}

func (h *FileHandler) ClearLaravelLog(r *fiberctx.Request) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(r.Ctx)
	if err != nil {
		return err
	}
	if err := h.service.ClearLaravelLog(r.Context(), r.TeamID, r.UserID, serverID, siteID, r.Params("file")); err != nil {
		return fiberctx.HandleError(r.Ctx, err)
	}
	return fiberctx.OK(r.Ctx, "Laravel log cleared", nil)
}

// ShowFile gets the content of a file using the encoded file parameter in the URL path
// Route: GET /servers/:serverId/sites/:id/files/:file
func (h *FileHandler) ShowFile(c *fiber.Ctx) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(c)
	if err != nil {
		return err
	}

	fileParam := c.Params("file")
	if fileParam == "" {
		return fiberctx.RespondBadRequest(c, fiberctx.MsgMissingRequiredParams)
	}

	// Decode the encrypted file parameter
	data, err := support.DecodeFileRouteParam(fileParam)
	if err != nil {
		return fiberctx.RespondBadRequest(c, fiberctx.MsgInvalidRequestBody)
	}

	content, err := h.service.GetFileContent(c.Context(), serverID, siteID, data.Path)
	if err != nil {
		return fiberctx.HandleError(c, err)
	}

	return fiberctx.OK(c, "File content retrieved", map[string]string{
		"content": content,
		"path":    data.Path,
	})
}

// UpdateFile updates the content of a file using the encoded file parameter in the URL path
// Route: PUT /servers/:serverId/sites/:id/files/:file
func (h *FileHandler) UpdateFile(c *fiber.Ctx) error {
	serverID, siteID, err := fiberctx.GetServerAndSiteID(c)
	if err != nil {
		return err
	}

	fileParam := c.Params("file")
	if fileParam == "" {
		return fiberctx.RespondBadRequest(c, fiberctx.MsgMissingRequiredParams)
	}

	// Decode the encrypted file parameter
	data, err := support.DecodeFileRouteParam(fileParam)
	if err != nil {
		return fiberctx.RespondBadRequest(c, fiberctx.MsgInvalidRequestBody)
	}

	req, err := fiberctx.MustParseAndValidate[struct {
		Content        string `json:"content"`
		RunConfigCache bool   `json:"run_config_cache"`
	}](c)
	if err != nil {
		return err
	}

	opts := services.UpdateFileOptions{
		FilePath:       data.Path,
		FileType:       data.Type,
		Content:        req.Content,
		RunConfigCache: req.RunConfigCache,
	}

	if err := h.service.UpdateFileContent(c.Context(), serverID, siteID, opts); err != nil {
		return fiberctx.HandleError(c, err)
	}

	return fiberctx.OK(c, "File updated successfully", nil)
}
