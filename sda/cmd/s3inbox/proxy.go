package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/lestrrat-go/jwx/v4/jwt"
	"github.com/minio/minio-go/v6/pkg/signer"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/database"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/helper"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/schema"
	"github.com/neicnordic/sensitive-data-archive/sda/v4/internal/userauth"
	broker "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/broker/v2"
	observability2 "github.com/neicnordic/sensitive-data-archive/sda/v4/pkg/observability"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
)

// proxy represents the toplevel object in this application
type proxy struct {
	s3Conf     s3InboxConfig
	s3Client   *s3.Client
	auth       userauth.Authenticator
	broker     broker.Broker
	database   database.Database
	client     *http.Client
	routingKey string
}

type s3InboxConfig struct {
	endpoint  string
	accessKey string
	secretKey string
	bucket    string
	region    string
	caCert    string
	readyPath string
}

// The Event struct
type Event struct {
	Operation string `json:"operation"`
	Username  string `json:"user"`
	Filepath  string `json:"filepath"`
	Filesize  int64  `json:"filesize"`
	Checksum  []any  `json:"encrypted_checksums"`
}

// Checksum used in the message
type Checksum struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

// S3RequestType is the type of request that we are currently proxying to the backend
type S3RequestType string

type ErrorResponse struct {
	XMLName xml.Name `xml:"Error"`
	Code    string   `xml:"Code"`
	Message string   `xml:"Message"`
}

// The different types of requests
const (
	Unsupported             = S3RequestType("Unsupported")
	ListObjectsV2           = S3RequestType("ListObjectsV2")
	ListObjects             = S3RequestType("ListObjects")
	PutObject               = S3RequestType("PutObject")
	UploadPart              = S3RequestType("UploadPart")
	CreateMultiPartUpload   = S3RequestType("CreateMultiPartUpload")
	CompleteMultiPartUpload = S3RequestType("CompleteMultiPartUpload")
	ListMultiPartUploads    = S3RequestType("ListMultiPartUploads")
	ListParts               = S3RequestType("ListParts")
	AbortMultiPartUpload    = S3RequestType("AbortMultiPartUpload")
	GetBucketLocation       = S3RequestType("GetBucketLocation")
	HeadObject              = S3RequestType("HeadObject")
	DeleteObject            = S3RequestType("DeleteObject")
)

// newProxy creates a new S3Proxy. This implements the ServerHTTP interface.
func newProxy(s3conf s3InboxConfig, s3Client *s3.Client, auth userauth.Authenticator, b broker.Broker, db database.Database, tlsConf *tls.Config, routingKey string) *proxy {
	return &proxy{
		s3Conf:   s3conf,
		s3Client: s3Client,
		auth:     auth,
		broker:   b,
		database: db,
		client: &http.Client{
			Transport: otelhttp.NewTransport(&http.Transport{TLSClientConfig: tlsConf}),
			Timeout:   30 * time.Second,
		},
		routingKey: routingKey,
	}
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, span := observability2.StartSpan(r.Context(), "handleRequest")
	defer span.End()

	token, err := p.auth.Authenticate(r)
	if err != nil {
		span.Warn("unauthorized user attempted request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("query", r.URL.RawQuery),
		)
		reportErrorToClient(span, http.StatusUnauthorized, "Unauthorized", w)

		return
	}

	s3RequestType := detectS3RequestType(r)
	switch s3RequestType {
	// These actions we just forward to the s3 backend after ensuring that requests have been made user specific by
	// prepareForwardPathAndQuery
	case ListObjects, ListObjectsV2, GetBucketLocation, UploadPart, ListMultiPartUploads, AbortMultiPartUpload, ListParts, HeadObject:
		p.forwardRequest(ctx, s3RequestType, w, r, token)
	case PutObject, CreateMultiPartUpload, CompleteMultiPartUpload:
		p.handleUpload(ctx, s3RequestType, w, r, token)
	case DeleteObject:
		p.handleRemove(ctx, s3RequestType, w, r, token)
	default:
		subj, ok := token.Subject()
		if !ok {
			reportErrorToClient(span, http.StatusBadRequest, "Bad subject", w)
		}
		span.Warn("attempted to do not allowed request",
			slog.String("user", subj),
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.String("query", r.URL.RawQuery),
		)

		reportErrorToClient(span, http.StatusForbidden, "Forbidden", w)
	}
}

// Report 500 to the user, log the original error
func (p *proxy) internalServerError(span observability2.Span, w http.ResponseWriter, tokenSubject, httpMethod, path, query string, err error) {
	span.Error("internal error",
		err,
		slog.String("user", tokenSubject),
		slog.String("method", httpMethod),
		slog.String("path", path),
		slog.String("query", query),
	)
	reportErrorToClient(span, http.StatusInternalServerError, "Internal Error", w)
}

// prepareForwardPathAndQuery prepares the new path and query to be used for the s3 request to be user specific when
// reaching the s3 backend
func (p *proxy) prepareForwardPathAndQuery(s3RequestType S3RequestType, originPath, originQuery, tokenSubject string) (string, string, error) {
	str, err := url.ParseRequestURI(originPath)
	if err != nil {
		return "", "", err
	}

	if str.Path == "" {
		return "", "", fmt.Errorf("invalid path: %s", originPath)
	}

	if strings.Contains(tokenSubject, "@") {
		tokenSubject = strings.ReplaceAll(tokenSubject, "@", "_")
	}

	path := strings.Split(str.Path, "/")
	if len(path) < 2 || path[1] == "" {
		return "", "", fmt.Errorf("invalid path: %s", originPath)
	}
	userNameInPath := path[1]
	if tokenSubject != userNameInPath {
		return "", "", fmt.Errorf("token supplied username: %s, but URL had: %s", tokenSubject, path[1])
	}

	var newPath, newQuery string
	switch s3RequestType {
	case GetBucketLocation:
		newPath = "/" + p.s3Conf.bucket
		newQuery = originQuery
	case ListObjects, ListObjectsV2, ListMultiPartUploads:
		newPath = "/" + p.s3Conf.bucket

		queryValues, err := url.ParseQuery(originQuery)
		if err != nil {
			return "", "", err
		}
		requiredPrefix := tokenSubject + "/"
		existingPrefix := queryValues.Get("prefix")
		switch {
		case existingPrefix == "":
			queryValues.Set("prefix", requiredPrefix)
		case existingPrefix == tokenSubject:
			queryValues.Set("prefix", requiredPrefix)
		case strings.HasPrefix(existingPrefix, requiredPrefix):
			queryValues.Set("prefix", existingPrefix)
		default:
			queryValues.Set("prefix", requiredPrefix+existingPrefix)
		}
		newQuery = queryValues.Encode()
	default:
		newPath = "/" + p.s3Conf.bucket + originPath
		newQuery = originQuery
	}

	return newPath, newQuery, nil
}

// forwardRequest forwards the request to the s3 backend after making request user specific, then forwards response to client
func (p *proxy) forwardRequest(ctx context.Context, s3RequestType S3RequestType, w http.ResponseWriter, r *http.Request, token jwt.Token) {
	subj, ok := token.Subject()
	if !ok {
		reportErrorToClient(nil, http.StatusBadRequest, "Bad subject", w)
	}
	ctx, span := observability2.StartSpan(ctx, "forwardRequest",
		attribute.String("s3RequestType", string(s3RequestType)),
		attribute.String("user", subj),
	)
	defer span.End()

	var err error
	r.URL.Path, r.URL.RawQuery, err = p.prepareForwardPathAndQuery(s3RequestType, r.URL.Path, r.URL.RawQuery, subj)
	if err != nil {
		span.Warn("bad request", slog.String("user", subj), slog.Any("error", err))
		reportErrorToClient(span, http.StatusBadRequest, "Bad Request", w)

		return
	}

	s3Response, err := p.forwardRequestToBackend(ctx, r)
	if err != nil {
		p.internalServerError(span, w, subj, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("forwarding error: %v", err))

		return
	}

	if err := p.forwardResponseToClient(s3Response, w); err != nil {
		p.internalServerError(span, w, subj, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to forward response to client: %v", err))
	}

	_ = s3Response.Body.Close()
}
func (p *proxy) handleUpload(ctx context.Context, s3RequestType S3RequestType, w http.ResponseWriter, r *http.Request, token jwt.Token) {
	username, ok := token.Subject()
	if !ok {
		reportErrorToClient(nil, http.StatusBadRequest, "Bad subject", w)
	}
	ctx, span := observability2.StartSpan(ctx, "handleUpload", attribute.String("user", username))
	defer span.End()

	var err error
	r.URL.Path, r.URL.RawQuery, err = p.prepareForwardPathAndQuery(s3RequestType, r.URL.Path, r.URL.RawQuery, username)
	if err != nil {
		span.Warn("bad request", slog.String("user", username), slog.Any("error", err))
		reportErrorToClient(span, http.StatusBadRequest, "Bad Request", w)

		return
	}

	s3FilePath := strings.Replace(r.URL.Path, "/"+p.s3Conf.bucket+"/", "", 1)
	filePath, err := formatUploadFilePath(helper.AnonymizeFilepath(s3FilePath, username))
	if err != nil {
		span.Warn("bad request", slog.String("user", username), slog.Any("error", err))
		reportErrorToClient(span, http.StatusBadRequest, "Bad Request", w)

		return
	}

	fileID, err := p.database.GetFileIDInInbox(ctx, username, filePath)
	if err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to check/get existing file id from database: %v", err))

		return
	}

	// if this is an upload request
	if fileID == "" { // nolint: nestif
		// Ideally this transaction should span the whole request processing, but for now just spans the RegisterFile
		tx, err := p.database.BeginTransaction(ctx)
		if err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to begin transaction, reason: %v", err))

			return
		}
		fileID, err = tx.RegisterFile(ctx, nil, p.s3Conf.endpoint+"/"+p.s3Conf.bucket, filePath, username)
		if err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to register file in database: %v", err))
			if err := tx.Rollback(); err != nil {
				span.Error("failed to rollback RegisterFile transaction", err)
			}

			return
		}
		if err := tx.Commit(); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to commit RegisterFile transaction, reason: %v", err))
			_ = tx.Rollback()

			return
		}
	}

	isReupload := false
	// check if the file already exists when an upload completes, in that case send an overwrite message when the s3 has responded with 200,
	// so that the FEGA portal is informed that a new version
	if s3RequestType == PutObject || s3RequestType == CompleteMultiPartUpload {
		isReupload, err = p.checkFileExists(ctx, s3FilePath)
		if err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, err)

			return
		}
	}

	s3Response, err := p.forwardRequestToBackend(ctx, r)
	if err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("forwarding error: %v", err))

		return
	}
	defer func() {
		_ = s3Response.Body.Close()
	}()

	// Send message to upstream and set file as uploaded in the database when upload is complete(PutObject / CompleteMultipartUpload)
	// nolint: nestif
	if s3Response.StatusCode == 200 && (s3RequestType == PutObject || s3RequestType == CompleteMultiPartUpload) {
		message, checksum, err := p.CreateMessageFromRequest(ctx, username, s3FilePath)
		if err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, err)

			return
		}

		if isReupload {
			span.Info("user reuploaded file",
				slog.String("file-path", filePath),
				slog.String("file-id", fileID),
				slog.String("checksum", checksum),
			)
			pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			if err := p.sendInboxRemoveMessage(pubCtx, username, fileID, s3FilePath); err != nil {
				p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, err)
				pubCancel()

				return
			}
			pubCancel()
		} else {
			span.Info("user uploaded file",
				slog.String("file-path", filePath),
				slog.String("file-id", fileID),
				slog.String("checksum", checksum),
			)
		}

		jsonMessage, err := json.Marshal(message)
		if err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to marshal rabbitmq message to json: %v", err))

			return
		}

		pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		if err := p.broker.Publish(pubCtx, p.routingKey, broker.Message{Key: fileID, Body: jsonMessage}); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("broker error: %v", err))
			pubCancel()

			return
		}
		pubCancel()

		if err := p.storeObjectSizeInDB(ctx, s3FilePath, fileID); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("storeObjectSizeInDB failed because: %v", err))

			return
		}

		if err := p.database.UpdateFileEventLog(ctx, fileID, "uploaded", "inbox", "{}", string(jsonMessage)); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("could not connect to db: %v", err))

			return
		}
	}

	if err := p.forwardResponseToClient(s3Response, w); err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to forward response to client: %v", err))
	}
}

func (p *proxy) forwardRequestToBackend(ctx context.Context, r *http.Request) (*http.Response, error) {
	p.resignHeader(r)
	// Redirect request
	nr, err := http.NewRequestWithContext(ctx, r.Method, p.s3Conf.endpoint+r.URL.String(), r.Body) // #nosec G704 -- endpoint and port controlled by configuration
	if err != nil {
		return nil, err
	}
	nr.Header = r.Header
	contentLength, _ := strconv.ParseInt(r.Header.Get("content-length"), 10, 64)
	nr.ContentLength = contentLength

	return p.client.Do(nr) // #nosec G704 -- endpoint and port controlled by configuration
}
func (p *proxy) forwardResponseToClient(s3Response *http.Response, w http.ResponseWriter) error {
	for header, values := range s3Response.Header {
		for _, value := range values {
			w.Header().Add(header, value)
		}
	}

	// Writing non-200 to the response before the headers propagate the error
	// to the s3cmd client.
	// Writing 200 here breaks uploads though, and writing non-200 codes after
	// the headers results in the error message always being
	// "MD5 Sums don't match!".
	if s3Response.StatusCode < 200 || s3Response.StatusCode > 299 {
		w.WriteHeader(s3Response.StatusCode)
	}

	if _, err := io.Copy(w, s3Response.Body); err != nil {
		return err
	}

	// Read any remaining data in the connection
	_, _ = io.ReadAll(s3Response.Body)

	return nil
}

// Function for signing the headers of the s3 requests
// Used for creating a signature for with the default
// credentials of the s3 service and the user's signature (authentication)
func (p *proxy) resignHeader(r *http.Request) *http.Request {
	r.Header.Del("X-Amz-Security-Token")
	r.Header.Del("X-Forwarded-Port")
	r.Header.Del("X-Forwarded-Proto")
	r.Header.Del("X-Forwarded-Host")
	r.Header.Del("X-Forwarded-For")
	r.Header.Del("X-Original-Uri")
	r.Header.Del("X-Real-Ip")
	r.Header.Del("X-Request-Id")
	r.Header.Del("X-Scheme")

	// Clients such as s3cmd send "Content-Length: 0" on bodiless requests, but
	// net/http does not put the header on the wire for a request without a body.
	// Signing it would make the backend verify a header it never received, which
	// Ceph RGW rejects with 403 (MinIO tolerates it).
	if r.ContentLength == 0 {
		r.Header.Del("Content-Length")
	}

	if strings.Contains(p.s3Conf.endpoint, "//") {
		host := strings.SplitN(p.s3Conf.endpoint, "//", 2)
		r.Host = host[1]
	}

	return signer.SignV4(*r, p.s3Conf.accessKey, p.s3Conf.secretKey, "", p.s3Conf.region)
}

// detectS3RequestType detects which s3 actions is being taken based upon the http method, path and query
// Allowed actions:
//
// * GetBucketLocation == GET /${bucket}?location
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_GetBucketLocation.html
//
// * ListObjectsV2 == GET /${bucket}?list-type=2
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjectsV2.html
// For ListObjectsV2 we enforce that the prefix query argument starts with the token.Subject() such that a user can
// only see files within a directory named by the token subject
//
// * ListObjects == GET /${bucket}
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListObjects.html
// Checked by making sure there are no query params that indicate other actions
// Checks that any of the following are not present in the query:
// "acl", "policy", "cors", "lifecycle", "versioning", "logging", "tagging", "encryption", "website", "notification",
//
//	"replication", "analytics", "metrics", "inventory", "ownershipControls", "publicAccessBlock", "object-lock"
//
// * PutObject == PUT /${bucket}/${object}
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_PutObject.html
// partNumber and uploadId query arguments not present
// We ensure x-amz-copy-source is not present to not allow CopyObject
//
// * UploadPart == PUT /${bucket}/${object}
// For aws docs see:  https://docs.aws.amazon.com/AmazonS3/latest/API/API_UploadPart.html
// partNumber and uploadId query arguments present
//
// * CreateMultiPartUpload == POST /${bucket}/${object}?uploads
// For aws docs see:  https://docs.aws.amazon.com/AmazonS3/latest/API/API_CreateMultipartUpload.html
//
// * CompleteMultiPartUpload == POST /${bucket}/${object}?uploadId
// For aws docs see:  https://docs.aws.amazon.com/AmazonS3/latest/API/API_CompleteMultipartUpload.html
//
// * AbortMultiPartUpload == DELETE /${bucket}/${object}?uploadId
// For aws docs see:  https://docs.aws.amazon.com/AmazonS3/latest/API/API_AbortMultipartUpload.html
//
// * DeleteObject == DELETE /${bucket}/${object}
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_DeleteObject.html
// Only allowed for objects that are still eligible for inbox actions, i.e. not yet ingested
//
// * ListParts == GET /${bucket}/${object}?uploadId
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListParts.html
//
// * ListMultiPartUploads == GET /${bucket}?uploads
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_ListMultipartUploads.html
//
// * HeadObject == HEAD /${bucket}/${object}
// For aws docs see: https://docs.aws.amazon.com/AmazonS3/latest/API/API_HeadObject.html
func detectS3RequestType(r *http.Request) S3RequestType {
	query := r.URL.Query()

	pathParts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	isBucketPath := len(pathParts) == 1 && pathParts[0] != ""
	isObjectPath := len(pathParts) > 1 && pathParts[0] != "" && pathParts[1] != ""

	switch {
	// Unsupported actions
	case query.Has("acl") || query.Has("policy") || query.Has("policyStatus") ||
		query.Has("cors") || query.Has("lifecycle") || query.Has("versioning") ||
		query.Has("logging") || query.Has("tagging") || query.Has("encryption") ||
		query.Has("website") || query.Has("notification") || query.Has("replication") ||
		query.Has("analytics") || query.Has("metrics") || query.Has("inventory") ||
		query.Has("ownershipControls") || query.Has("publicAccessBlock") || query.Has("object-lock") ||
		query.Has("abac") || query.Has("accelerate") || query.Has("intelligent-tiering") ||
		query.Has("metadata") || query.Has("metadataTable") || query.Has("requestPayment") ||
		query.Has("legal-hold") || query.Has("annotation") || query.Has("annotations") ||
		query.Has("retention") || query.Has("versions"):
		return Unsupported
		// ListObjectsV2
	case r.Method == http.MethodGet && isBucketPath && query.Get("list-type") == "2":
		return ListObjectsV2
	case r.Method == http.MethodGet && isBucketPath && query.Has("uploads"):
		return ListMultiPartUploads
	case r.Method == http.MethodGet && isObjectPath && query.Has("uploadId"):
		return ListParts
	case r.Method == http.MethodGet && isBucketPath && query.Has("location"):
		return GetBucketLocation
	case r.Method == http.MethodGet && isBucketPath:
		return ListObjects
	case r.Method == http.MethodHead && isObjectPath:
		return HeadObject
	case r.Method == http.MethodPut && isObjectPath && !query.Has("partNumber") && !query.Has("uploadId") && r.Header.Get("x-amz-copy-source") == "" && r.Header.Get("x-amz-rename-source") == "":
		return PutObject
	case r.Method == http.MethodPut && isObjectPath && query.Has("partNumber") && query.Has("uploadId") && r.Header.Get("x-amz-copy-source") == "":
		return UploadPart
	case r.Method == http.MethodPost && isObjectPath && query.Has("uploads"):
		return CreateMultiPartUpload
	case r.Method == http.MethodPost && isObjectPath && query.Has("uploadId"):
		return CompleteMultiPartUpload
	case r.Method == http.MethodDelete && isObjectPath && query.Has("uploadId"):
		return AbortMultiPartUpload
	case r.Method == http.MethodDelete && isObjectPath:
		return DeleteObject
	default:
		return Unsupported
	}
}

// CreateMessageFromRequest is a function that can take a http request and
// figure out the correct rabbitmq message to send from it.
func (p *proxy) CreateMessageFromRequest(ctx context.Context, username, s3FilePath string) (Event, string, error) {
	event := Event{}
	checksum := Checksum{}
	var err error

	checksum.Value, event.Filesize, err = p.requestInfo(ctx, s3FilePath)
	if err != nil {
		return event, "", fmt.Errorf("could not get checksum information: %s", err)
	}

	// Case for simple upload
	event.Operation = "upload"
	event.Filepath = s3FilePath

	event.Username = username
	checksum.Type = "md5"
	event.Checksum = []any{checksum}

	return event, checksum.Value, nil
}

// RequestInfo is a function that makes a request to the S3 and collects
// the etag and size information for the uploaded document
func (p *proxy) requestInfo(ctx context.Context, filePath string) (string, int64, error) {
	input := &s3.HeadObjectInput{
		Bucket: aws.String(p.s3Conf.bucket),
		Key:    aws.String(filePath),
	}

	result, err := p.s3Client.HeadObject(ctx, input)
	if err != nil {
		return "", 0, err
	}

	if result == nil || result.ETag == nil || result.ContentLength == nil {
		return "", 0, errors.New("unexpected response from s3, HeadObject response contains nil information")
	}

	return strings.Trim(*result.ETag, "\""), *result.ContentLength, nil
}

// checkFileExists makes a request to the S3 to check whether the file already
// is uploaded. Returns a bool indicating whether the file was found.
func (p *proxy) checkFileExists(ctx context.Context, s3FilePath string) (bool, error) {
	result, err := p.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.s3Conf.bucket),
		Key:    aws.String(s3FilePath),
	})

	if err != nil && strings.Contains(err.Error(), "StatusCode: 404") {
		return false, nil
	}

	return result != nil, err
}

// handleRemove handles removal of an object from the inbox for the RemoveObject request type.
// Only objects that are still eligible for inbox actions (registered, uploaded, already
// disabled or previously removed, i.e. not yet ingested) can be removed this way. Unlike
// "disabled" (used for cancellation, which leaves the object in storage), "removed" marks
// that the object has actually been removed from the inbox storage backend.
func (p *proxy) handleRemove(ctx context.Context, s3RequestType S3RequestType, w http.ResponseWriter, r *http.Request, token jwt.Token) {
	username, ok := token.Subject()
	if !ok {
		reportErrorToClient(nil, http.StatusBadRequest, "Bad subject", w)
	}
	ctx, span := observability2.StartSpan(ctx, "handleRemove", attribute.String("user", username))
	defer span.End()

	var err error
	r.URL.Path, r.URL.RawQuery, err = p.prepareForwardPathAndQuery(s3RequestType, r.URL.Path, r.URL.RawQuery, username)
	if err != nil {
		span.Warn("bad request from user", slog.Any("error", err))
		reportErrorToClient(span, http.StatusBadRequest, "Bad Request", w)

		return
	}

	s3FilePath := strings.Replace(r.URL.Path, "/"+p.s3Conf.bucket+"/", "", 1)
	filePath, err := formatUploadFilePath(helper.AnonymizeFilepath(s3FilePath, username))
	if err != nil {
		span.Warn("bad request from user", slog.Any("error", err))
		reportErrorToClient(span, http.StatusBadRequest, "Bad Request", w)

		return
	}

	fileID, err := p.database.GetFileIDInInbox(ctx, username, filePath)
	if err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to check existing file id from database: %v", err))

		return
	}
	if fileID == "" {
		span.Warn("user: %s, attempted to remove file not eligible for removal", slog.String("file-path", filePath))
		reportErrorToClient(span, http.StatusNotFound, "Not Found", w)

		return
	}

	s3Response, err := p.forwardRequestToBackend(ctx, r)
	if err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("forwarding error: %v", err))

		return
	}
	defer func() {
		_ = s3Response.Body.Close()
	}()

	if s3Response.StatusCode >= 200 && s3Response.StatusCode < 300 {
		pubCtx, pubCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		if err := p.sendInboxRemoveMessage(pubCtx, username, fileID, s3FilePath); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, err)
			pubCancel()

			return
		}
		pubCancel()

		if err := p.database.UpdateFileEventLog(ctx, fileID, "removed", username, "{}", "{}"); err != nil {
			p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("could not connect to db: %v", err))

			return
		}

		span.Info("file removed", slog.String("file-id", fileID))
	}

	if err := p.forwardResponseToClient(s3Response, w); err != nil {
		p.internalServerError(span, w, username, r.Method, r.URL.Path, r.URL.RawQuery, fmt.Errorf("failed to forward response to client: %v", err))
	}
}

// sendInboxRemoveMessage sends an inbox-remove message to the broker, used both when a
// file is overwritten by a reupload and when a file is explicitly removed by the user.
func (p *proxy) sendInboxRemoveMessage(ctx context.Context, username, fileID, s3FilePath string) error {
	msg := schema.InboxRemove{
		User:      username,
		FilePath:  s3FilePath,
		Operation: "remove",
	}

	jsonMessage, err := json.Marshal(msg)
	if err != nil {
		return err
	}

	return p.broker.Publish(ctx, p.routingKey, broker.Message{
		Key:  fileID,
		Body: jsonMessage,
	})
}

// FormatUploadFilePath ensures that path separators are "/", and returns error if the
// filepath contains a disallowed character matched with regex
func formatUploadFilePath(filePath string) (string, error) {
	// Check for mixed "\" and "/" in filepath. Stop and throw an error if true so that
	// we do not end up with unintended folder structure when applying ReplaceAll below
	if strings.Contains(filePath, "\\") && strings.Contains(filePath, "/") {
		return filePath, errors.New("filepath contains mixed '\\' and '/' characters")
	}

	// make any windows path separators linux compatible
	outPath := strings.ReplaceAll(filePath, "\\", "/")

	// [\x00-\x1F\x7F] is the control character set
	re := regexp.MustCompile(`[\\<>"\|\x00-\x1F\x7F\!\*\'\(\)\;\:\@\&\=\+\$\,\?\%\#\[\]]`)

	disallowedChars := re.FindAllString(outPath, -1)
	if disallowedChars != nil {
		return outPath, fmt.Errorf("filepath contains disallowed characters: %+v", strings.Join(disallowedChars, ", "))
	}

	return outPath, nil
}

// Write the error and its status code to the response
func reportErrorToClient(span observability2.Span, errorCode int, message string, w http.ResponseWriter) {
	errorResponse := ErrorResponse{
		Code:    http.StatusText(errorCode),
		Message: message,
	}
	w.WriteHeader(errorCode)
	xmlData, err := xml.Marshal(errorResponse)
	if err != nil {
		span.Error("failed to marshal error response", err)

		return
	}
	// write the error message to the response
	_, err = io.Writer.Write(w, xmlData)
	if err != nil {
		span.Error("failed to write response", err)
	}
}

func (p *proxy) storeObjectSizeInDB(ctx context.Context, s3FilePath, fileID string) error {
	o, err := p.s3Client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(p.s3Conf.bucket),
		Key:    aws.String(s3FilePath),
	})
	if err != nil {
		return err
	}

	if o.ContentLength == nil {
		return errors.New("s3 content length not available")
	}

	return p.database.SetSubmissionFileSize(ctx, fileID, *o.ContentLength)
}
