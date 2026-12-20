package core

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"app/generated"

	"google.golang.org/protobuf/proto"
)

// PhotosCreateMediaItems is the shared commit RPC observed for both ordinary
// images and linked Live Photos; pairing changes the request body, not the RPC.
const photosCreateMediaItemsEndpoint = "https://photosdata-pa.googleapis.com/6439526531001121323/16538846908252377752"

type Api struct {
	job               *fileJob
	check             checkpoint
	transferLabel     string
	account           string
	rpc               *rpcBudget
	androidAPIVersion int64
	model             string
	make              string
	clientVersionCode int64
	userAgent         string
	language          string
	authData          string
	client            *http.Client
	authResponseCache map[string]string
	commitEndpoint    string
	commitRetryConfig *RetryConfig
	saver             bool
	useQuota          bool
}

type AuthResponse struct {
	Expiry string
	Auth   string
}

// ApiOptions selects the account and per-run upload policy for an API client.
type ApiOptions struct {
	// Account is the credential email to use; empty means the selected account.
	Account  string
	Proxy    string
	Saver    bool
	UseQuota bool
}

// NewApi creates a client for the account in opts using the loaded credential store.
func NewApi(opts ApiOptions) (*Api, error) {
	account := currentConfig().Account
	email := opts.Account
	if email == "" {
		email = account.Selected
	}
	if email == "" {
		return nil, fmt.Errorf("no account is selected")
	}
	credentials := ""
	for _, c := range account.Credentials {
		params, err := url.ParseQuery(c)
		if err != nil {
			continue
		}
		if strings.EqualFold(params.Get("Email"), email) {
			credentials = c
		}
	}
	if len(credentials) == 0 {
		return nil, fmt.Errorf("no credentials found for account %s", email)
	}

	api, err := newAPIFromCredential(credentials, opts.Proxy)
	if err != nil {
		return nil, err
	}
	if api.account == "" {
		api.account = normalizeRPCAccount(email)
	}
	api.saver = opts.Saver
	api.useQuota = opts.UseQuota
	return api, nil
}

func newAPIFromCredential(credentials string, proxy string) (*Api, error) {
	params, err := url.ParseQuery(credentials)
	if err != nil {
		return nil, fmt.Errorf("failed to parse credentials: %w", err)
	}

	client, err := NewHTTPClientWithProxy(proxy)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP client: %w", err)
	}

	api := &Api{
		account:           normalizeRPCAccount(params.Get("Email")),
		androidAPIVersion: 28,
		model:             "Pixel XL",
		make:              "Google",
		clientVersionCode: 49029607,
		language:          params.Get("lang"),
		authData:          strings.TrimSpace(credentials),
		client:            client,
		authResponseCache: map[string]string{
			"Expiry": "0",
			"Auth":   "",
		},
	}

	api.userAgent = fmt.Sprintf(
		"com.google.android.apps.photos/%d (Linux; U; Android 9; %s; %s; Build/PQ2A.190205.001; Cronet/127.0.6510.5) (gzip)",
		api.clientVersionCode,
		api.language,
		api.model,
	)

	return api, nil
}

func (a *Api) BearerToken() (string, error) {
	expiryStr := a.authResponseCache["Expiry"]
	expiry, err := strconv.ParseInt(expiryStr, 10, 64)
	if err != nil {
		return "", fmt.Errorf("invalid expiry time: %w", err)
	}

	if expiry <= time.Now().Unix() {
		resp, err := a.getAuthToken()
		if err != nil {
			return "", fmt.Errorf("failed to get auth token: %w", err)
		}
		a.authResponseCache = resp
	}

	if token, ok := a.authResponseCache["Auth"]; ok && token != "" {
		return token, nil
	}

	return "", errors.New("auth response does not contain bearer token")
}

func (a *Api) getAuthToken() (map[string]string, error) {
	authDataValues, err := url.ParseQuery(a.authData)
	if err != nil {
		return nil, fmt.Errorf("failed to parse auth data: %w", err)
	}

	authRequestData := url.Values{}
	for key, values := range authDataValues {
		authRequestData[key] = append([]string(nil), values...)
	}
	authRequestData.Set("app", "com.google.android.apps.photos")
	authRequestData.Set("callerPkg", "com.google.android.apps.photos")
	authRequestData.Del("it_caveat_types")
	authRequestData.Del("assertion_jwt")

	var tokenBinding *tokenBindingSession
	if alias := authRequestData.Get("token_binding_alias"); alias != "" {
		var assertionJWT string
		tokenBinding, assertionJWT, err = newTokenBindingSession(alias)
		if err != nil {
			return nil, fmt.Errorf("failed to prepare token binding assertion: %w", err)
		}
		authRequestData.Set("assertion_jwt", assertionJWT)
	}
	authRequestData.Del("token_binding_alias")

	headers := map[string]string{
		"Accept-Encoding": "gzip",
		"app":             "com.google.android.apps.photos",
		"Connection":      "Keep-Alive",
		"Content-Type":    "application/x-www-form-urlencoded",
		"device":          authRequestData.Get("androidId"),
		"User-Agent":      "GoogleAuth/1.4 (Pixel XL PQ2A.190205.001); gzip",
	}

	req, err := http.NewRequest(
		"POST",
		"https://android.googleapis.com/auth",
		strings.NewReader(authRequestData.Encode()),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("auth request failed after retries: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Check for errors
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := ReadResponseBody(resp)
		return make(map[string]string), fmt.Errorf("request failed with status %d: %s", resp.StatusCode, string(body))
	}

	// Parse the response body
	bodyBytes, err := ReadResponseBody(resp)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	// Parse the key=value response format
	parsedAuthResponse := make(map[string]string)
	for _, line := range strings.Split(string(bodyBytes), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			parsedAuthResponse[parts[0]] = parts[1]
		}
	}
	if err := decryptTokenEncryptedResponse(parsedAuthResponse, tokenBinding); err != nil {
		return nil, err
	}

	// Validate we got the required fields
	if parsedAuthResponse["Auth"] == "" {
		return nil, errors.New("auth response missing Auth token")
	}
	if parsedAuthResponse["Expiry"] == "" {
		return nil, errors.New("auth response missing Expiry")
	}

	return parsedAuthResponse, nil
}

// Obtain a file upload token from the Google Photos API.
func (a *Api) newSession(shaHashB64 string, fileSize int64) (string, error) {
	// Create the protobuf message
	protoBody := generated.GetUploadToken{
		F1:            2,
		F2:            2,
		F3:            1,
		F4:            3,
		FileSizeBytes: fileSize,
	}

	// Serialize the protobuf message
	serializedData, err := proto.Marshal(&protoBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal protobuf: %w", err)
	}

	// Get the bearer token
	bearerToken, err := a.BearerToken()
	if err != nil {
		return "", fmt.Errorf("failed to get bearer token: %w", err)
	}

	// Prepare headers
	headers := map[string]string{
		"Accept-Encoding":         "gzip",
		"Accept-Language":         a.language,
		"Content-Type":            "application/x-protobuf",
		"User-Agent":              a.userAgent,
		"Authorization":           "Bearer " + bearerToken,
		"X-Goog-Hash":             "sha1=" + shaHashB64,
		"X-Upload-Content-Length": strconv.Itoa(int(fileSize)),
	}

	// Create the request
	req, err := http.NewRequest(
		"POST",
		"https://photos.googleapis.com/data/upload/uploadmedia/interactive",
		bytes.NewReader(serializedData),
	)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// Make the request
	resp, err := a.startRequest(req)
	if err != nil {
		return "", fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Check for errors
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := ReadResponseBody(resp)
		return "", fmt.Errorf("request failed with status %d: %s", resp.StatusCode, string(body))
	}

	// Get the upload token from headers
	uploadToken := resp.Header.Get("X-GUploader-UploadID")
	if uploadToken == "" {
		return "", errors.New("response missing X-GUploader-UploadID header")
	}

	if smart == nil && len(uploadRoutes()) > 0 {
		if endpoint := resumeURL(resp.Header); endpoint != "" {
			return endpoint, nil
		}
	}
	return uploadToken, nil
}

func (a *Api) budget() *rpcBudget {
	if a.rpc != nil {
		return a.rpc
	}
	if a.account != "" {
		return rpcBudgetFor(a.account)
	}
	return nil
}

func (a *Api) clockNow() time.Time {
	if b := a.budget(); b != nil {
		return b.clock.Now()
	}
	return time.Now()
}

func (a *Api) waitRPCCooldown(ctx context.Context) error {
	if b := a.budget(); b != nil {
		return b.waitCooldown(ctx)
	}
	if ctx != nil {
		return ctx.Err()
	}
	return nil
}

func (a *Api) doPhotosDataRPC(ctx context.Context, kind rpcKind, req *http.Request) (*http.Response, error) {
	b := a.budget()
	var dispatchedAt time.Time
	var start time.Time
	if b != nil {
		var err error
		dispatchedAt, err = b.acquire(ctx, kind)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", errRPCNotDispatched, err)
		}
		start = b.clock.Now()
	}

	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}

	if b != nil {
		if resp.StatusCode == http.StatusTooManyRequests {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), b.clock.Now())
			b.onRateLimit(dispatchedAt, retryAfter)
		} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			b.onSuccess(b.clock.Now().Sub(start))
		}
	}
	return resp, nil
}

// Check library for existing files with the hash
func (a *Api) FindRemoteMediaByHash(shaHash []byte) (string, error) {
	return a.findRemoteMediaByHash(context.Background(), shaHash, rpcCheck)
}

func (a *Api) FindRemoteMediaByHashContext(ctx context.Context, shaHash []byte) (string, error) {
	return a.findRemoteMediaByHash(ctx, shaHash, rpcCheck)
}

func (a *Api) findRemoteMediaByHash(ctx context.Context, shaHash []byte, kind rpcKind) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Create and initialize the protobuf message with all required nested structures
	protoBody := generated.HashCheck{
		Field1: &generated.HashCheckField1Type{
			Field1: &generated.HashCheckField1TypeField1Type{
				Sha1Hash: shaHash,
			},
			Field2: &generated.HashCheckField1TypeField2Type{},
		},
	}

	// Serialize the protobuf message
	serializedData, err := proto.Marshal(&protoBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal protobuf: %w", err)
	}

	// Get the bearer token
	bearerToken, err := a.BearerToken()
	if err != nil {
		return "", fmt.Errorf("failed to get bearer token: %w", err)
	}

	// Prepare headers
	headers := map[string]string{
		"Accept-Encoding": "gzip",
		"Accept-Language": a.language,
		"Content-Type":    "application/x-protobuf",
		"User-Agent":      a.userAgent,
		"Authorization":   "Bearer " + bearerToken,
	}

	const maxRateLimitRetries = 2
	var lastErr error
	for attempt := 0; attempt <= maxRateLimitRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}

		// Create the request
		req, err := http.NewRequestWithContext(
			ctx,
			"POST",
			"https://photosdata-pa.googleapis.com/6439526531001121323/5084965799730810217",
			bytes.NewReader(serializedData),
		)
		if err != nil {
			return "", fmt.Errorf("failed to create request: %w", err)
		}

		// Set headers
		for k, v := range headers {
			req.Header.Set(k, v)
		}

		// Make the request through the shared per-account RPC budget
		resp, err := a.doPhotosDataRPC(ctx, kind, req)
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", fmt.Errorf("查重网络请求失败: %w", err)
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), a.clockNow())
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			_ = resp.Body.Close()
			lastErr = classifyHTTPStatus(resp.StatusCode, retryAfter)
			if resp.StatusCode == http.StatusTooManyRequests && attempt < maxRateLimitRetries && a.budget() != nil {
				continue
			}
			return "", lastErr
		}

		// Parse the response body
		bodyBytes, err := ReadResponseBody(resp)
		_ = resp.Body.Close()
		if err != nil {
			return "", fmt.Errorf("failed to read response body: %w", err)
		}

		var pbResp generated.RemoteMatches
		if err := proto.Unmarshal(bodyBytes, &pbResp); err != nil {
			return "", fmt.Errorf("failed to unmarshal protobuf: %w", err)
		}

		return pbResp.GetMediaKey(), nil
	}

	return "", lastErr
}

// UploadProgressCallback is called with progress updates during file upload
// attempt is 1-based (1 = first attempt, 2 = first retry, etc.)
type UploadProgressCallback func(bytesUploaded, bytesTotal int64, attempt int)

func (a *Api) UploadFile(ctx context.Context, filePath string, uploadToken string) (ScottyFinalizeToken, error) {
	return a.UploadFileWithProgress(ctx, filePath, uploadToken, nil)
}

func (a *Api) UploadFileWithProgress(ctx context.Context, filePath string, uploadToken string, onProgress UploadProgressCallback) (ScottyFinalizeToken, error) {
	// Get file size first (needed for progress tracking)
	fileInfo, err := os.Stat(filePath)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("error getting file info: %w", err)
	}
	if smart != nil {
		return a.smartUpload(ctx, filePath, uploadToken, fileInfo, onProgress)
	}
	fileSize := fileInfo.Size()

	uploadURL := "https://photos.googleapis.com/data/upload/uploadmedia/interactive?upload_id=" + uploadToken
	routes := uploadRoutes()
	start := 0
	if len(routes) > 0 {
		start = int((nextUpload.Add(1) - 1) % uint64(len(routes)))
		if index, ok := ctx.Value(fixedKey{}).(int); ok && index >= 0 {
			routes = []string{routes[index%len(routes)]}
			start = 0
		}
	}
	resumable := len(routes) > 0 && resumeURL(http.Header{"X-Goog-Upload-Url": {uploadToken}}) != ""
	if resumable {
		uploadURL = uploadToken
	}
	retryConfig := DefaultRetryConfig()

	var lastErr error
	for attempt := 0; attempt <= retryConfig.MaxRetries; attempt++ {
		attemptNum := attempt + 1 // 1-based for display

		// Check context before each attempt
		if ctx.Err() != nil {
			return ScottyFinalizeToken{}, ctx.Err()
		}

		// Wait before retry (skip on first attempt)
		if attempt > 0 {
			delay := CalculateBackoff(attempt-1, retryConfig)
			select {
			case <-ctx.Done():
				return ScottyFinalizeToken{}, ctx.Err()
			case <-time.After(delay):
			}
		}

		// Open file fresh for each attempt - this is the key to not loading into memory
		file, err := os.Open(filePath)
		if err != nil {
			return ScottyFinalizeToken{}, fmt.Errorf("error opening file: %w", err)
		}

		ip := ""
		if len(routes) > 0 {
			ip = routes[(start+attempt)%len(routes)]
		}
		client, cleanup := routeClient(a.client, ip)
		var offset int64
		if resumable && attempt > 0 {
			bearer, e := a.BearerToken()
			if e == nil {
				offset, e = queryOffset(ctx, client, uploadURL, bearer, fileSize)
			}
			if e == nil {
				_, e = file.Seek(offset, io.SeekStart)
			}
			if e != nil {
				cleanup()
				file.Close()
				lastErr = e
				continue
			}
		}
		if onProgress != nil {
			onProgress(offset, fileSize, attemptNum)
		}
		// Wrap file in progress reader if callback provided
		var reader io.Reader = file
		if onProgress != nil {
			reader = NewProgressReader(file, fileSize-offset, func(bytesRead, total int64) {
				onProgress(offset+bytesRead, fileSize, attemptNum)
			})
		}

		attemptCtx, cancel := context.WithCancel(ctx)
		var timer *time.Timer
		if ip != "" {
			timer = time.AfterFunc(2*time.Minute, cancel)
			reader = &activityReader{Reader: reader, timer: timer}
		}
		if b, ok := ctx.Value(budgetKey{}).(*budget); ok {
			reader = &budgetReader{Reader: reader, b: b}
		}
		result, err := a.doUploadRequest(attemptCtx, client, uploadURL, reader, resumable, offset, fileSize)
		if timer != nil {
			timer.Stop()
		}
		cancel()
		cleanup()
		closeErr := file.Close() // Close file after request completes (success or fail)
		if err == nil && closeErr != nil {
			return ScottyFinalizeToken{}, fmt.Errorf("error closing file: %w", closeErr)
		}

		if err == nil {
			return result, nil
		}

		lastErr = err

		// Don't retry on context cancellation
		if ctx.Err() != nil {
			return ScottyFinalizeToken{}, ctx.Err()
		}
	}

	return ScottyFinalizeToken{}, fmt.Errorf("upload failed after %d attempts: %w", retryConfig.MaxRetries+1, lastErr)
}

// doUploadRequest performs a single upload attempt
func (a *Api) doUploadRequest(ctx context.Context, client *http.Client, uploadURL string, reader io.Reader, resumable bool, offset, size int64) (ScottyFinalizeToken, error) {
	req, err := http.NewRequestWithContext(ctx, "PUT", uploadURL, reader)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("error creating request: %w", err)
	}

	// Use chunked transfer encoding (don't set ContentLength)
	req.ContentLength = -1
	if resumable {
		req.Method = "POST"
		req.ContentLength = size - offset
		req.Header.Set("X-Goog-Upload-Command", "upload, finalize")
		req.Header.Set("X-Goog-Upload-Offset", strconv.FormatInt(offset, 10))
	}

	bearerToken, err := a.BearerToken()
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("failed to get bearer token: %w", err)
	}

	req.Header.Set("Accept-Encoding", "gzip")
	req.Header.Set("Accept-Language", a.language)
	req.Header.Set("User-Agent", a.userAgent)
	req.Header.Set("Authorization", "Bearer "+bearerToken)

	resp, err := client.Do(req)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Check for non-success status codes (includes retryable 5xx/429 and non-retryable 4xx)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := ReadResponseBody(resp)
		return ScottyFinalizeToken{}, fmt.Errorf("request failed with status %d: %s", resp.StatusCode, string(body))
	}

	bodyBytes, err := ReadResponseBody(resp)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("failed to read response body: %w", err)
	}
	token, err := ParseScottyFinalizeToken(bodyBytes)
	if err != nil {
		return ScottyFinalizeToken{}, fmt.Errorf("invalid upload finalize response: %w", err)
	}
	return token, nil
}

// CommitUpload commits the upload to Google Photos
func (a *Api) CommitUpload(
	uploadResponseDecoded *generated.CommitToken,
	fileName string,
	sha1Hash []byte,
	uploadTimestamp int64,
) (string, error) {
	if uploadTimestamp == 0 {
		uploadTimestamp = time.Now().Unix()
	}

	var qualityVal int64 = 3
	if a.saver {
		qualityVal = 1
		a.model = "Pixel 2"
	}

	if a.useQuota {
		a.model = "Pixel 8"
	}

	unknownInt := int64(46000000)

	// Create the protobuf message
	protoBody := generated.CommitUpload{
		Field1: &generated.CommitUploadField1Type{
			Field1: &generated.CommitUploadField1TypeField1Type{
				Field1: uploadResponseDecoded.Field1,
				Field2: uploadResponseDecoded.Field2,
			},
			FileName: fileName,
			Sha1Hash: sha1Hash,
			Field4: &generated.CommitUploadField1TypeField4Type{
				FileLastModifiedTimestamp: uploadTimestamp,
				Field2:                    unknownInt,
			},
			Quality: qualityVal,
			Field10: 1,
		},
		Field2: &generated.CommitUploadField2Type{
			Model:             a.model,
			Make:              a.make,
			AndroidApiVersion: a.androidAPIVersion,
		},
		Field3: []byte{1, 3},
	}

	// Serialize the protobuf message
	serializedData, err := proto.Marshal(&protoBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal protobuf: %w", err)
	}

	if a.job != nil {
		a.job.payload = serializedData
		return "", errQueued
	}
	return a.commitSerialized(serializedData)
}

func (a *Api) CommitLivePhoto(input LivePhotoCreateRequest) (string, error) {
	return a.CommitLivePhotoContext(context.Background(), input)
}

func (a *Api) CommitLivePhotoContext(ctx context.Context, input LivePhotoCreateRequest) (string, error) {
	serializedData, err := BuildLivePhotoCreateMediaItemsRequest(input)
	if err != nil {
		return "", fmt.Errorf("build Live Photo create request: %w", err)
	}
	return a.commitSerializedContext(ctx, serializedData)
}

func (a *Api) ReconcileLivePhoto(input LivePhotoReconcileRequest) (string, error) {
	return a.ReconcileLivePhotoContext(context.Background(), input)
}

func (a *Api) ReconcileLivePhotoContext(ctx context.Context, input LivePhotoReconcileRequest) (string, error) {
	serializedData, err := BuildLivePhotoReconcileMediaItemsRequest(input)
	if err != nil {
		return "", fmt.Errorf("build Live Photo reconcile request: %w", err)
	}
	return a.commitSerializedContext(ctx, serializedData)
}

func (a *Api) commitSerialized(serializedData []byte) (string, error) {
	return a.commitSerializedContext(context.Background(), serializedData)
}

func (a *Api) commitSerializedContext(ctx context.Context, serializedData []byte) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	retryConfig := DefaultRetryConfig()
	if a.commitRetryConfig != nil {
		retryConfig = *a.commitRetryConfig
	}
	var lastErr error
	for attempt := 0; attempt <= retryConfig.MaxRetries; attempt++ {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if attempt > 0 {
			if errors.Is(lastErr, errRateLimited) {
				if err := a.waitRPCCooldown(ctx); err != nil {
					return "", err
				}
			} else {
				delay := CalculateBackoff(attempt-1, retryConfig)
				t := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					t.Stop()
					return "", ctx.Err()
				case <-t.C:
				}
			}
		}
		mediaKey, retryable, err := a.doCommitRequestContext(ctx, serializedData)
		if err == nil {
			return mediaKey, nil
		}
		lastErr = err
		if !retryable {
			return "", fmt.Errorf("commit failed after %d attempt(s): %w", attempt+1, lastErr)
		}
	}
	return "", fmt.Errorf("commit failed after %d attempts: %w", retryConfig.MaxRetries+1, lastErr)
}

func (a *Api) doCommitRequest(serializedData []byte) (mediaKey string, retryable bool, err error) {
	return a.doCommitRequestContext(context.Background(), serializedData)
}

func (a *Api) doCommitRequestContext(ctx context.Context, serializedData []byte) (mediaKey string, retryable bool, err error) {
	bodyBytes, retryable, err := a.commitBody(ctx, serializedData)
	if err != nil {
		return "", retryable, err
	}
	// HTTP success may mean the media item already exists even when the minimal
	// response schema cannot validate it. Do not retry and risk a duplicate commit.
	mediaKey, err = parseCreateMediaItemsResponse(bodyBytes)
	if err != nil {
		return "", false, fmt.Errorf("failed to parse accepted response: %w", err)
	}
	return mediaKey, false, nil
}

func (a *Api) commitBody(ctx context.Context, serializedData []byte) ([]byte, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bearerToken, err := a.BearerToken()
	if err != nil {
		return nil, true, fmt.Errorf("failed to get bearer token: %w", err)
	}

	headers := map[string]string{
		"accept-Encoding":          "gzip",
		"accept-Language":          a.language,
		"content-Type":             "application/x-protobuf",
		"user-Agent":               a.userAgent,
		"authorization":            "Bearer " + bearerToken,
		"x-goog-ext-173412678-bin": "CgcIAhClARgC",
		"x-goog-ext-174067345-bin": "CgIIAg==",
	}

	endpoint := a.commitEndpoint
	if endpoint == "" {
		endpoint = photosCreateMediaItemsEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(serializedData))
	if err != nil {
		return nil, false, fmt.Errorf("failed to create request: %w", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	resp, err := a.doPhotosDataRPC(ctx, rpcCommit, req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		return nil, true, fmt.Errorf("提交网络请求失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), a.clockNow())
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode == http.StatusConflict {
			return nil, false, errConflict
		}
		return nil, ShouldRetry(resp, nil), classifyHTTPStatus(resp.StatusCode, retryAfter)
	}

	bodyBytes, err := ReadResponseBody(resp)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read accepted response body: %w", err)
	}

	return bodyBytes, false, nil
}

// parseCreateMediaItemsResponse decodes only the verified media-key path. The
// generated minimal schema leaves every other private response field unknown,
// so proto.Unmarshal preserves forward compatibility without guessing types.
func parseCreateMediaItemsResponse(responseBytes []byte) (string, error) {
	var response generated.CreateMediaItemsResponse
	if err := proto.Unmarshal(responseBytes, &response); err != nil {
		return "", fmt.Errorf("unmarshal create-media response: %w", err)
	}
	for _, item := range response.GetItem() {
		if mediaKey := item.GetResultItem().GetMediaKey(); mediaKey != "" {
			return mediaKey, nil
		}
	}
	return "", fmt.Errorf("upload rejected by API: media key is empty or missing")
}

// CreateAlbum creates a new album with the given name and initial media items.
// Returns the album media key for subsequent AddMediaToAlbum calls.
func (a *Api) CreateAlbum(albumName string, mediaKeys []string) (string, error) {
	return a.CreateAlbumContext(context.Background(), albumName, mediaKeys)
}

func (a *Api) CreateAlbumContext(ctx context.Context, albumName string, mediaKeys []string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Build media keys structure
	protoMediaKeys := make([]*generated.CreateAlbumField4Type, len(mediaKeys))
	for i, key := range mediaKeys {
		protoMediaKeys[i] = &generated.CreateAlbumField4Type{
			Field1: &generated.CreateAlbumField4TypeField1Type{
				MediaKey: key,
			},
		}
	}

	// Create the protobuf message
	protoBody := generated.CreateAlbum{
		AlbumName: albumName,
		Timestamp: time.Now().Unix(),
		Field3:    1,
		MediaKeys: protoMediaKeys,
		Field6:    &generated.CreateAlbumField6Type{},
		Field7:    &generated.CreateAlbumField7Type{Field1: 3},
		DeviceInfo: &generated.CreateAlbumField8Type{
			Model:             a.model,
			Make:              a.make,
			AndroidApiVersion: a.androidAPIVersion,
		},
	}

	// Serialize the protobuf message
	serializedData, err := proto.Marshal(&protoBody)
	if err != nil {
		return "", fmt.Errorf("failed to marshal protobuf: %w", err)
	}

	// Get the bearer token
	bearerToken, err := a.BearerToken()
	if err != nil {
		return "", fmt.Errorf("failed to get bearer token: %w", err)
	}

	// Prepare headers
	headers := map[string]string{
		"Accept-Encoding":          "gzip",
		"Accept-Language":          a.language,
		"Content-Type":             "application/x-protobuf",
		"User-Agent":               a.userAgent,
		"Authorization":            "Bearer " + bearerToken,
		"x-goog-ext-173412678-bin": "CgcIAhClARgC",
		"x-goog-ext-174067345-bin": "CgIIAg==",
	}

	// Create the request
	req, err := http.NewRequestWithContext(
		ctx,
		"POST",
		"https://photosdata-pa.googleapis.com/6439526531001121323/8386163679468898444",
		bytes.NewReader(serializedData),
	)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// Make the request through the shared per-account RPC budget
	resp, err := a.doPhotosDataRPC(ctx, rpcAlbum, req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	// Check for errors
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), a.clockNow())
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", classifyHTTPStatus(resp.StatusCode, retryAfter)
	}

	// Parse the response body
	bodyBytes, err := ReadResponseBody(resp)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	var pbResp generated.CreateAlbumResponse
	if err := proto.Unmarshal(bodyBytes, &pbResp); err != nil {
		return "", fmt.Errorf("failed to unmarshal protobuf: %w", err)
	}

	// Get album media key from response
	if pbResp.GetField1() == nil {
		return "", fmt.Errorf("create album failed: invalid response structure")
	}

	albumMediaKey := pbResp.GetField1().GetAlbumMediaKey()
	if albumMediaKey == "" {
		return "", fmt.Errorf("create album failed: no album media key returned")
	}

	return albumMediaKey, nil
}

// AddMediaToAlbum adds media items to an existing album.
func (a *Api) AddMediaToAlbum(albumMediaKey string, mediaKeys []string) error {
	return a.AddMediaToAlbumContext(context.Background(), albumMediaKey, mediaKeys)
}

func (a *Api) AddMediaToAlbumContext(ctx context.Context, albumMediaKey string, mediaKeys []string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	// Create the protobuf message
	protoBody := generated.AddMediaToAlbum{
		MediaKeys:     mediaKeys,
		AlbumMediaKey: albumMediaKey,
		Field5:        &generated.AddMediaToAlbumField5Type{Field1: 2},
		DeviceInfo: &generated.AddMediaToAlbumField6Type{
			Model:             a.model,
			Make:              a.make,
			AndroidApiVersion: a.androidAPIVersion,
		},
		Timestamp: time.Now().Unix(),
	}

	// Serialize the protobuf message
	serializedData, err := proto.Marshal(&protoBody)
	if err != nil {
		return fmt.Errorf("failed to marshal protobuf: %w", err)
	}

	// Get the bearer token
	bearerToken, err := a.BearerToken()
	if err != nil {
		return fmt.Errorf("failed to get bearer token: %w", err)
	}

	// Prepare headers
	headers := map[string]string{
		"Accept-Encoding":          "gzip",
		"Accept-Language":          a.language,
		"Content-Type":             "application/x-protobuf",
		"User-Agent":               a.userAgent,
		"Authorization":            "Bearer " + bearerToken,
		"x-goog-ext-173412678-bin": "CgcIAhClARgC",
		"x-goog-ext-174067345-bin": "CgIIAg==",
	}

	// Create the request
	req, err := http.NewRequestWithContext(
		ctx,
		"POST",
		"https://photosdata-pa.googleapis.com/6439526531001121323/484917746253879292",
		bytes.NewReader(serializedData),
	)
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	// Set headers
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	// Make the request through the shared per-account RPC budget
	resp, err := a.doPhotosDataRPC(ctx, rpcAlbum, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()

	// Check for errors
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), a.clockNow())
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return classifyHTTPStatus(resp.StatusCode, retryAfter)
	}

	return nil
}
