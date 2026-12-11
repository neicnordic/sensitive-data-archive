package handlers

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/download/config"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/download/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/download/middleware"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/cmd/download/streaming"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/audit"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"go.opentelemetry.io/otel/attribute"
)

// resolvedBase holds the shared file resolution state.
type resolvedBase struct {
	file     *database.File
	location string
	authCtx  middleware.AuthContext
}

// resolvedFile holds the result of resolving a file for download.
type resolvedFile struct {
	resolvedBase
	publicKey string
	newHeader []byte
	etag      string
}

// resolveFileBase performs auth, permission check, file lookup,
// and storage resolution common to both full-download and content-only endpoints.
// Returns (nil, false) if an error response was already sent.
func (h *Handlers) resolveFileBase(ctx context.Context, c *gin.Context) (*resolvedBase, bool) {
	fileID := c.Param("fileId")

	ctx, span := observability.StartSpan(ctx, "resolveFileBase", attribute.String("file-id", fileID))
	defer span.End()

	// Get auth context
	authCtx, ok := middleware.GetAuthContext(c)
	if !ok {
		problemJSON(c, http.StatusUnauthorized, "authentication required")

		return nil, false
	}

	// Permission check: return 403 for both "no access" AND "not found" (no existence leakage)
	if !config.JWTAllowAllData() {
		hasPermission, err := h.db.CheckFilePermission(ctx, fileID, authCtx.Datasets)
		if err != nil {
			span.Error("failed to check file permission", err)
			problemJSON(c, http.StatusInternalServerError, "failed to check file permission")

			return nil, false
		}

		if !hasPermission {
			problemJSON(c, http.StatusForbidden, "access denied")
			h.auditDenied(c)

			return nil, false
		}
	}

	// Get file from DB
	file, err := h.db.GetFileByID(ctx, fileID)
	if err != nil {
		span.Warn("failed to retrieve file info", slog.Any("error", err))
		problemJSON(c, http.StatusInternalServerError, "failed to retrieve file info")

		return nil, false
	}

	if file == nil {
		// Return 403 (not 404) to avoid leaking file existence
		problemJSON(c, http.StatusForbidden, "access denied")
		h.auditDenied(c)

		return nil, false
	}

	if file.ArchivePath == "" {
		span.Warn("file has no archive path")
		problemJSON(c, http.StatusInternalServerError, "file not in archive")

		return nil, false
	}

	// Determine storage location
	var location string
	if file.ArchiveLocation != "" {
		location = file.ArchiveLocation
	} else {
		if h.storageReader == nil {
			span.Error("storage reader not configured", nil)
			problemJSON(c, http.StatusInternalServerError, "storage not configured")

			return nil, false
		}

		span.Warn("file has no archive_location stored, falling back to FindFile search")

		location, err = h.storageReader.FindFile(ctx, file.ArchivePath)
		if err != nil {
			span.Error("failed to find file in storage", err)
			problemJSON(c, http.StatusInternalServerError, "file not found in storage")

			return nil, false
		}
	}

	return &resolvedBase{
		file:     file,
		location: location,
		authCtx:  authCtx,
	}, true
}

// resolveFileForDownload wraps resolveFileBase, extracts a public key,
// and invokes gRPC re-encryption.
func (h *Handlers) resolveFileForDownload(ctx context.Context, c *gin.Context) (*resolvedFile, bool) {
	ctx, span := observability.StartSpan(ctx, "resolveFileForDownload")
	defer span.End()

	// Extract public key from headers
	publicKey, errorCode, detail := extractPublicKey(c)
	if errorCode != "" {
		problemJSONWithCode(c, http.StatusBadRequest, detail, errorCode)

		return nil, false
	}

	base, ok := h.resolveFileBase(ctx, c)
	if !ok {
		return nil, false
	}

	// Validate file has header
	if len(base.file.Header) == 0 {
		span.Warn("file has no header")
		problemJSON(c, http.StatusInternalServerError, "file header not available")

		return nil, false
	}

	// Re-encrypt header
	if h.reencryptClient == nil {
		span.Error("reencrypt client not configured", nil)
		problemJSON(c, http.StatusInternalServerError, "reencrypt service not configured")

		return nil, false
	}

	newHeader, err := h.reencryptClient.ReencryptHeader(ctx, base.file.Header, publicKey)
	if err != nil {
		span.Warn("failed to reencrypt header", slog.Any("error", err))
		problemJSON(c, http.StatusInternalServerError, "failed to prepare file for download")

		return nil, false
	}

	// ETag from re-encrypted header (full SHA-256)
	hash := sha256.Sum256(newHeader)
	etag := fmt.Sprintf(`"%x"`, hash[:])

	return &resolvedFile{
		resolvedBase: *base,
		publicKey:    publicKey,
		newHeader:    newHeader,
		etag:         etag,
	}, true
}

// contentDisposition returns the Content-Disposition header value for a file download.
// Appends .c4gh extension if not already present.
func contentDisposition(submittedPath string) string {
	filename := filepath.Base(submittedPath)
	if !strings.HasSuffix(filename, ".c4gh") {
		filename += ".c4gh"
	}

	return mime.FormatMediaType("attachment", map[string]string{"filename": filename})
}

// DownloadFile handles file download by stable ID.
// GET /files/:fileId
func (h *Handlers) DownloadFile(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "DownloadFile")
	defer span.End()

	resolved, ok := h.resolveFileForDownload(ctx, c)
	if !ok {
		return
	}

	file := resolved.file

	// Open file reader from storage
	if h.storageReader == nil {
		span.Error("storage reader not configured", nil)
		problemJSON(c, http.StatusInternalServerError, "storage not configured")
		h.auditFailed(c, resolved.authCtx, file, "storage not configured")

		return
	}

	fileReader, err := h.storageReader.NewFileReadSeeker(ctx, resolved.location, file.ArchivePath)
	if err != nil {
		span.Warn("failed to open file", slog.Any("error", err))
		problemJSON(c, http.StatusInternalServerError, "failed to open file")
		h.auditFailed(c, resolved.authCtx, file, "failed to open file")

		return
	}

	// Calculate total size
	newHeaderSize := int64(len(resolved.newHeader))
	totalSize := newHeaderSize + file.ArchiveSize

	// If-Range check
	honorRange := streaming.CheckIfRange(c.GetHeader("If-Range"), resolved.etag, time.Time{})

	// Parse Range header
	var rangeSpec *streaming.RangeSpec
	rangeHeader := c.GetHeader("Range")
	if rangeHeader != "" && honorRange {
		var rangeErr error
		rangeSpec, rangeErr = streaming.ParseRangeHeader(rangeHeader, totalSize)
		if errors.Is(rangeErr, streaming.ErrRangeInvalid) {
			fileReader.Close()
			problemJSONWithCode(c, http.StatusBadRequest, "invalid range header", "RANGE_INVALID")

			return
		}
		if errors.Is(rangeErr, streaming.ErrRangeNotSatisfiable) {
			fileReader.Close()
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", totalSize))
			problemJSON(c, http.StatusRequestedRangeNotSatisfiable, "range not satisfiable")

			return
		}
	}

	// Set response headers
	c.Header("Accept-Ranges", "bytes")
	c.Header("ETag", resolved.etag)
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", contentDisposition(file.SubmittedPath))
	c.Header("Cache-Control", "private, max-age=60, must-revalidate")

	// Stream the file
	err = streaming.StreamFile(streaming.StreamConfig{
		Writer:             c.Writer,
		NewHeader:          resolved.newHeader,
		FileReader:         fileReader,
		ArchiveFileSize:    file.ArchiveSize,
		OriginalHeaderSize: 0,
		Range:              rangeSpec,
	})
	if err != nil {
		span.Warn("error streaming file", slog.Any("error", err))
		h.auditFailed(c, resolved.authCtx, file, "streaming error")

		return
	}

	// Audit event on completion
	h.auditLogger.Log(ctx, audit.Event{
		Event:         audit.EventCompleted,
		UserID:        resolved.authCtx.Subject,
		FileID:        file.ID,
		DatasetID:     file.DatasetID,
		CorrelationID: c.GetString("correlationId"),
		Path:          c.Request.URL.Path,
		HTTPStatus:    c.Writer.Status(),
	})
}

// HeadFile handles HEAD requests for file metadata.
// HEAD /files/:fileId
func (h *Handlers) HeadFile(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "HeadFile")
	defer span.End()

	resolved, ok := h.resolveFileForDownload(ctx, c)
	if !ok {
		return
	}

	file := resolved.file

	// Calculate total size: re-encrypted header + archive body
	totalSize := int64(len(resolved.newHeader)) + file.ArchiveSize

	// Set response headers
	c.Header("Content-Length", fmt.Sprintf("%d", totalSize))
	c.Header("ETag", resolved.etag)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Disposition", contentDisposition(file.SubmittedPath))
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Cache-Control", "private, max-age=60, must-revalidate")

	c.Status(http.StatusOK)
}

// resolvedContentFile holds the result of resolving a file for body-only content access.
type resolvedContentFile struct {
	resolvedBase
	etag string
}

// contentETag computes a stable ETag from file ID and archive size.
// This is recipient-independent (no re-encrypted header involved).
func contentETag(fileID string, archiveSize int64) string {
	hash := sha256.Sum256([]byte(fileID + ":" + strconv.FormatInt(archiveSize, 10)))

	return fmt.Sprintf(`"%x"`, hash[:])
}

// resolveFileForContent wraps resolveFileBase and computes the basic content ETag.
func (h *Handlers) resolveFileForContent(ctx context.Context, c *gin.Context) (*resolvedContentFile, bool) {
	ctx, span := observability.StartSpan(ctx, "resolveFileForContent")
	defer span.End()

	base, ok := h.resolveFileBase(ctx, c)
	if !ok {
		return nil, false
	}

	etag := contentETag(base.file.ID, base.file.ArchiveSize)

	return &resolvedContentFile{
		resolvedBase: *base,
		etag:         etag,
	}, true
}

// GetFileHeader handles requests for the re-encrypted file header only.
// GET /files/:fileId/header
func (h *Handlers) GetFileHeader(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "GetFileHeader")
	defer span.End()

	resolved, ok := h.resolveFileForDownload(ctx, c)
	if !ok {
		return
	}

	file := resolved.file

	// Stable content ETag (same value /content would return)
	cETag := contentETag(file.ID, file.ArchiveSize)

	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", fmt.Sprintf("%d", len(resolved.newHeader)))
	c.Header("SDA-Content-ETag", cETag)
	c.Data(http.StatusOK, "application/octet-stream", resolved.newHeader)

	h.auditLogger.Log(ctx, audit.Event{
		Event:         audit.EventHeader,
		UserID:        resolved.authCtx.Subject,
		FileID:        file.ID,
		DatasetID:     file.DatasetID,
		CorrelationID: c.GetString("correlationId"),
		Path:          c.Request.URL.Path,
		HTTPStatus:    c.Writer.Status(),
	})
}

// HeadFileHeader handles HEAD requests for the file header metadata.
// HEAD /files/:fileId/header
func (h *Handlers) HeadFileHeader(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "HeadFileHeader")
	defer span.End()

	resolved, ok := h.resolveFileForDownload(ctx, c)
	if !ok {
		return
	}

	file := resolved.file
	cETag := contentETag(file.ID, file.ArchiveSize)

	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Length", fmt.Sprintf("%d", len(resolved.newHeader)))
	c.Header("SDA-Content-ETag", cETag)
	c.Status(http.StatusOK)
}

// GetFileContent handles requests for the file body (archive data without header).
// GET /files/:fileId/content
func (h *Handlers) GetFileContent(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "GetFileContent")
	defer span.End()

	resolved, ok := h.resolveFileForContent(ctx, c)
	if !ok {
		return
	}

	file := resolved.file

	// Open file reader from storage
	if h.storageReader == nil {
		span.Error("storage reader not configured", nil)
		problemJSON(c, http.StatusInternalServerError, "storage not configured")
		h.auditFailed(c, resolved.authCtx, file, "storage not configured")

		return
	}

	fileReader, err := h.storageReader.NewFileReadSeeker(ctx, resolved.location, file.ArchivePath)
	if err != nil {
		span.Warn("failed to open file", slog.Any("error", err))
		problemJSON(c, http.StatusInternalServerError, "failed to open file")
		h.auditFailed(c, resolved.authCtx, file, "failed to open file")

		return
	}

	// If-Range check
	honorRange := streaming.CheckIfRange(c.GetHeader("If-Range"), resolved.etag, time.Time{})

	// Parse Range header
	var rangeSpec *streaming.RangeSpec
	rangeHeader := c.GetHeader("Range")
	if rangeHeader != "" && honorRange {
		var rangeErr error
		rangeSpec, rangeErr = streaming.ParseRangeHeader(rangeHeader, file.ArchiveSize)
		if errors.Is(rangeErr, streaming.ErrRangeInvalid) {
			fileReader.Close()
			problemJSONWithCode(c, http.StatusBadRequest, "invalid range header", "RANGE_INVALID")

			return
		}
		if errors.Is(rangeErr, streaming.ErrRangeNotSatisfiable) {
			fileReader.Close()
			c.Header("Content-Range", fmt.Sprintf("bytes */%d", file.ArchiveSize))
			problemJSON(c, http.StatusRequestedRangeNotSatisfiable, "range not satisfiable")

			return
		}
	}

	// Set response headers
	c.Header("Accept-Ranges", "bytes")
	c.Header("ETag", resolved.etag)
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Cache-Control", "private, max-age=60, must-revalidate")

	// Stream the body only
	err = streaming.StreamBodyOnly(streaming.StreamBodyConfig{
		Writer:          c.Writer,
		FileReader:      fileReader,
		ArchiveFileSize: file.ArchiveSize,
		Range:           rangeSpec,
	})
	if err != nil {
		span.Warn("error streaming file content", slog.Any("error", err))
		h.auditFailed(c, resolved.authCtx, file, "streaming error")

		return
	}

	// Audit event on completion
	h.auditLogger.Log(ctx, audit.Event{
		Event:         audit.EventContent,
		UserID:        resolved.authCtx.Subject,
		FileID:        file.ID,
		DatasetID:     file.DatasetID,
		CorrelationID: c.GetString("correlationId"),
		Path:          c.Request.URL.Path,
		HTTPStatus:    c.Writer.Status(),
	})
}

// HeadFileContent handles HEAD requests for the file content metadata.
// HEAD /files/:fileId/content
func (h *Handlers) HeadFileContent(c *gin.Context) {
	ctx, span := observability.StartSpan(c.Request.Context(), "HeadFileContent")
	defer span.End()

	resolved, ok := h.resolveFileForContent(ctx, c)
	if !ok {
		return
	}

	file := resolved.file

	c.Header("Content-Length", fmt.Sprintf("%d", file.ArchiveSize))
	c.Header("ETag", resolved.etag)
	c.Header("Accept-Ranges", "bytes")
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Cache-Control", "private, max-age=60, must-revalidate")
	c.Status(http.StatusOK)
}
