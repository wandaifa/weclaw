package messaging

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/fastclaw-ai/weclaw/ilink"
)

const (
	cdnBaseURL          = "https://novac2c.cdn.weixin.qq.com/c2c"
	maxCDNDownloadBytes = 100 << 20 // 100 MiB safety cap
)

var cdnDownloadIdleTimeout = 30 * time.Second

// UploadedFile holds the result of a CDN upload.
type UploadedFile struct {
	DownloadParam string // encrypted query param for download
	AESKeyHex     string // hex-encoded AES key
	FileSize      int    // plaintext size
	CipherSize    int    // ciphertext size
}

// UploadFileToCDN encrypts and uploads a file to the WeChat CDN.
func UploadFileToCDN(ctx context.Context, client *ilink.Client, data []byte, toUserID string, mediaType int) (*UploadedFile, error) {
	// Generate random filekey and AES key
	filekey := make([]byte, 16)
	aeskey := make([]byte, 16)
	if _, err := rand.Read(filekey); err != nil {
		return nil, fmt.Errorf("generate filekey: %w", err)
	}
	if _, err := rand.Read(aeskey); err != nil {
		return nil, fmt.Errorf("generate aeskey: %w", err)
	}

	filekeyHex := hex.EncodeToString(filekey)
	aeskeyHex := hex.EncodeToString(aeskey)

	// Calculate MD5 of plaintext
	hash := md5.Sum(data)
	rawMD5 := hex.EncodeToString(hash[:])

	// Calculate ciphertext size (PKCS7 padding)
	cipherSize := aesECBPaddedSize(len(data))

	// Get upload URL from iLink API
	uploadReq := &ilink.GetUploadURLRequest{
		FileKey:     filekeyHex,
		MediaType:   mediaType,
		ToUserID:    toUserID,
		RawSize:     len(data),
		RawFileMD5:  rawMD5,
		FileSize:    cipherSize,
		NoNeedThumb: true,
		AESKey:      aeskeyHex,
		BaseInfo:    ilink.BaseInfo{},
	}

	uploadResp, err := client.GetUploadURL(ctx, uploadReq)
	if err != nil {
		return nil, fmt.Errorf("get upload URL: %w", err)
	}
	if uploadResp.Ret != 0 {
		return nil, fmt.Errorf("get upload URL failed: ret=%d errmsg=%s", uploadResp.Ret, uploadResp.ErrMsg)
	}

	// Encrypt data with AES-128-ECB
	encrypted, err := encryptAESECB(data, aeskey)
	if err != nil {
		return nil, fmt.Errorf("encrypt: %w", err)
	}

	// Upload to CDN: prefer server-provided full URL, fall back to param-based construction
	cdnURL := strings.TrimSpace(uploadResp.UploadFullURL)
	if cdnURL == "" {
		if uploadResp.UploadParam == "" {
			return nil, fmt.Errorf("getuploadurl returned no upload URL (need upload_full_url or upload_param)")
		}
		cdnURL = fmt.Sprintf("%s/upload?encrypted_query_param=%s&filekey=%s",
			cdnBaseURL, url.QueryEscape(uploadResp.UploadParam), url.QueryEscape(filekeyHex))
	}

	downloadParam, err := uploadToCDN(ctx, encrypted, cdnURL)
	if err != nil {
		return nil, fmt.Errorf("CDN upload: %w", err)
	}

	return &UploadedFile{
		DownloadParam: downloadParam,
		AESKeyHex:     aeskeyHex,
		FileSize:      len(data),
		CipherSize:    cipherSize,
	}, nil
}

// AESKeyToBase64 converts a hex AES key to base64 format for message items.
func AESKeyToBase64(hexKey string) string {
	return base64.StdEncoding.EncodeToString([]byte(hexKey))
}

// DownloadFileFromCDN downloads and decrypts a file from the WeChat CDN.
func DownloadFileFromCDN(ctx context.Context, encryptQueryParam, aesKeyBase64 string) ([]byte, error) {
	return DownloadMediaFromCDN(ctx, &ilink.MediaInfo{
		EncryptQueryParam: encryptQueryParam,
		AESKey:            aesKeyBase64,
	}, "")
}

// DownloadMediaFromCDN downloads and optionally decrypts a CDN media item.
// It prefers media.FullURL over param-based URL construction, prefers
// imageAESKeyHex over media.AESKey, and enforces an inactivity stall timeout
// instead of a fixed total duration cap.
func DownloadMediaFromCDN(ctx context.Context, media *ilink.MediaInfo, imageAESKeyHex string) ([]byte, error) {
	if media == nil {
		return nil, fmt.Errorf("CDN download: media info is nil")
	}

	downloadURL := strings.TrimSpace(media.FullURL)
	if downloadURL == "" {
		param := strings.TrimSpace(media.EncryptQueryParam)
		if param == "" {
			return nil, fmt.Errorf("CDN download: missing full_url and encrypt_query_param")
		}
		downloadURL = fmt.Sprintf("%s/download?encrypted_query_param=%s",
			cdnBaseURL, url.QueryEscape(param))
	}

	var aesKey []byte
	var err error
	if hexKey := strings.TrimSpace(imageAESKeyHex); hexKey != "" {
		aesKey, err = hex.DecodeString(hexKey)
		if err != nil {
			return nil, fmt.Errorf("decode image aeskey hex: %w", err)
		}
		if len(aesKey) != aes.BlockSize {
			return nil, fmt.Errorf("decode image aeskey hex: got %d bytes, want %d", len(aesKey), aes.BlockSize)
		}
	} else if b64Key := strings.TrimSpace(media.AESKey); b64Key != "" {
		aesKey, err = parseCDNAESKey(b64Key)
		if err != nil {
			return nil, err
		}
	}

	payload, err := fetchCDNWithIdleTimeout(ctx, downloadURL)
	if err != nil {
		return nil, err
	}
	if len(aesKey) == 0 {
		return payload, nil
	}
	return decryptAESECB(payload, aesKey)
}

func parseCDNAESKey(aesKeyBase64 string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(aesKeyBase64)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(aesKeyBase64)
		if err != nil {
			return nil, fmt.Errorf("decode AES key base64: %w", err)
		}
	}
	if len(decoded) == aes.BlockSize {
		return decoded, nil
	}
	if len(decoded) == aes.BlockSize*2 {
		key, hexErr := hex.DecodeString(string(decoded))
		if hexErr != nil {
			return nil, fmt.Errorf("decode AES key hex: %w", hexErr)
		}
		return key, nil
	}
	return nil, fmt.Errorf("invalid AES key length: decoded %d bytes (expected 16 or 32)", len(decoded))
}

func fetchCDNWithIdleTimeout(ctx context.Context, downloadURL string) ([]byte, error) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var stalled atomic.Bool
	idleTimer := time.AfterFunc(cdnDownloadIdleTimeout, func() {
		stalled.Store(true)
		cancel()
	})
	defer idleTimer.Stop()

	resetIdle := func() {
		if !stalled.Load() {
			idleTimer.Reset(cdnDownloadIdleTimeout)
		}
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create download request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		if stalled.Load() && ctx.Err() == nil {
			return nil, fmt.Errorf("CDN download stalled (no response within %s)", cdnDownloadIdleTimeout)
		}
		return nil, fmt.Errorf("download from CDN: %w", err)
	}
	defer resp.Body.Close()
	resetIdle()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("CDN download HTTP %d: %s", resp.StatusCode, string(body))
	}

	var buf bytes.Buffer
	chunk := make([]byte, 32*1024)
	limited := io.LimitReader(resp.Body, maxCDNDownloadBytes+1)
	for {
		n, readErr := limited.Read(chunk)
		if n > 0 {
			resetIdle()
			if buf.Len()+n > maxCDNDownloadBytes {
				return nil, fmt.Errorf("CDN download exceeds maximum size (%d bytes)", maxCDNDownloadBytes)
			}
			buf.Write(chunk[:n])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			if stalled.Load() && ctx.Err() == nil {
				return nil, fmt.Errorf("CDN download stalled (no data within %s)", cdnDownloadIdleTimeout)
			}
			return nil, fmt.Errorf("read CDN response: %w", readErr)
		}
	}
	return buf.Bytes(), nil
}

// decryptAESECB decrypts data encrypted with AES-128-ECB and removes PKCS7 padding.
func decryptAESECB(ciphertext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("ciphertext is not a multiple of block size")
	}

	plaintext := make([]byte, len(ciphertext))
	for i := 0; i < len(ciphertext); i += aes.BlockSize {
		block.Decrypt(plaintext[i:i+aes.BlockSize], ciphertext[i:i+aes.BlockSize])
	}

	// Remove PKCS7 padding
	if len(plaintext) == 0 {
		return plaintext, nil
	}
	padLen := int(plaintext[len(plaintext)-1])
	if padLen > aes.BlockSize || padLen == 0 {
		return nil, fmt.Errorf("invalid PKCS7 padding")
	}
	return plaintext[:len(plaintext)-padLen], nil
}

func uploadToCDN(ctx context.Context, encrypted []byte, cdnURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cdnURL, bytes.NewReader(encrypted))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/octet-stream")

	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("CDN upload HTTP %d: %s", resp.StatusCode, string(body))
	}

	downloadParam := resp.Header.Get("X-Encrypted-Param")
	if downloadParam == "" {
		return "", fmt.Errorf("CDN upload: missing X-Encrypted-Param header")
	}

	return downloadParam, nil
}

// encryptAESECB encrypts data using AES-128-ECB with PKCS7 padding.
func encryptAESECB(plaintext, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	// PKCS7 padding
	padLen := aes.BlockSize - (len(plaintext) % aes.BlockSize)
	padded := make([]byte, len(plaintext)+padLen)
	copy(padded, plaintext)
	for i := len(plaintext); i < len(padded); i++ {
		padded[i] = byte(padLen)
	}

	// ECB mode: encrypt each block independently
	encrypted := make([]byte, len(padded))
	for i := 0; i < len(padded); i += aes.BlockSize {
		block.Encrypt(encrypted[i:i+aes.BlockSize], padded[i:i+aes.BlockSize])
	}

	return encrypted, nil
}

func aesECBPaddedSize(plaintextSize int) int {
	return (plaintextSize/aes.BlockSize + 1) * aes.BlockSize
}
