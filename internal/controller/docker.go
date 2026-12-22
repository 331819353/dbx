package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
)

// docker 是只使用標準函式庫的 Docker Engine API 客戶端，經 Unix socket 連線。
type docker struct{ http *http.Client }

// statusError 保留 Docker 的 HTTP 狀態，讓呼叫方辨別「不存在」與「已存在」。
type statusError struct {
	code    int
	message string
}

// Error 實作 error 介面。
func (e *statusError) Error() string { return fmt.Sprintf("docker %d: %s", e.code, e.message) }

// hasStatus 判斷錯誤是否為指定的 Docker 狀態碼。
func hasStatus(err error, code int) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == code
}

// newDocker 建立固定連向指定 socket 的客戶端。
func newDocker(socket string) *docker {
	return &docker{http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}}}
}

// call 發送請求；out 非 nil 時解析 JSON。逾時由 ctx 控制。
func (d *docker) call(ctx context.Context, method, path string, query url.Values, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	target := "http://docker" + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		var e struct{ Message string }
		data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
		if json.Unmarshal(data, &e) != nil {
			e.Message = string(data)
		}
		return &statusError{res.StatusCode, e.Message}
	}
	if out == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// pull 下載映像。Docker 在下載失敗時仍回 200，錯誤寫在串流內，因此必須逐筆檢查。
func (d *docker) pull(ctx context.Context, repo, tag string) error {
	target := "http://docker/images/create?" + url.Values{"fromImage": {repo}, "tag": {tag}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, nil)
	if err != nil {
		return err
	}
	res, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode >= 400 {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
		return &statusError{res.StatusCode, string(data)}
	}
	decoder := json.NewDecoder(res.Body)
	for {
		var line struct{ Error string }
		if err := decoder.Decode(&line); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		if line.Error != "" {
			return errors.New(line.Error)
		}
	}
}
