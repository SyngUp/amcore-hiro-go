package cloudlibrary

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

const blobOp = "blobstore PUT"

func (u *upload) put(ctx context.Context, spec, out dict, data []byte) (int, error) {
	ops := array(object(spec, "upload-info"), "operations")
	if len(ops) == 0 {
		return 0, protocolError(blobOp, "missing operations")
	}
	start := u.cfg.clock()
	var sent, code int
	for _, raw := range ops {
		op, _ := raw.(dict)
		if str(op, "method") != http.MethodPut {
			return 0, protocolError(blobOp, "invalid method")
		}
		p := data
		if _, exists := op["content"]; exists {
			content := object(op, "content")
			off, ok := content["offset"].(int64)
			n, valid := content["length"].(int64)
			if str(content, "type") != "byterange" || !ok || !valid || off < 0 || n <= 0 || n > int64(len(data))-off {
				return 0, protocolError(blobOp, "invalid byte range")
			}
			p = data[off : off+n]
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, str(op, "endpoint"), bytes.NewReader(p))
		if err != nil {
			return 0, err
		}
		if req.URL.User != nil || req.URL.Host == "" {
			return 0, protocolError(blobOp, "invalid endpoint")
		}
		req.ContentLength = int64(len(p))
		if err := u.requiredHeaders(req, array(op, "requiredHeaders"), p); err != nil {
			return 0, err
		}
		code, err = u.sendPart(req)
		if err != nil {
			return 0, err
		}
		sent += len(p)
	}
	out["response-code"] = code
	out["upload-seconds"] = max(int64(1), int64(u.cfg.clock().Sub(start)/time.Second))
	return sent, nil
}

func (u *upload) requiredHeaders(req *http.Request, headers []any, p []byte) error {
	for _, raw := range headers {
		h, _ := raw.(dict)
		key := str(h, "key")
		value := str(h, "value")
		generate, _ := h["clientGenerated"].(bool)
		switch strings.ToLower(key) {
		case "", "cookie", "authorization", "x-token", "x-dsid", "x-apple-actionsignature":
			return protocolError(blobOp, "invalid required header")
		case "content-length":
			if n, ok := h["value"].(int64); ok {
				value = strconv.FormatInt(n, 10)
			}
			if value != "" && value != strconv.Itoa(len(p)) {
				return protocolError(blobOp, "range length mismatch")
			}
			continue // net/http derives this header from Request.ContentLength
		case "date":
			if generate || value == "" {
				value = u.cfg.clock().UTC().Format(http.TimeFormat)
			}
		case "content-md5":
			if generate || value == "" {
				sum := md5.Sum(p)
				value = base64.StdEncoding.EncodeToString(sum[:])
			}
		}
		req.Header.Set(key, value)
	}
	return nil
}

func (u *upload) sendPart(req *http.Request) (int, error) {
	resp, err := u.cfg.httpClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, &ProtocolError{Op: blobOp, HTTPStatus: resp.StatusCode, Err: ErrUploadRejected}
	}
	_, err = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, err
}
