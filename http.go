package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"syscall"
	"time"
)

var errTLSVerify = errors.New("TLS 证书校验失败")

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

func isPermanentTLSErr(err error) bool {
	if errors.Is(err, errTLSVerify) {
		return true
	}
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var sysErr x509.SystemRootsError
	var verifyErr *tls.CertificateVerificationError
	if errors.As(err, &unknown) || errors.As(err, &invalid) || errors.As(err, &hostErr) || errors.As(err, &sysErr) || errors.As(err, &verifyErr) {
		return true
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	return err != nil && strings.HasPrefix(err.Error(), "x509: ")
}

func safeNetErr(err error) string {
	if err == nil {
		return ""
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		err = ue.Err
	}
	if dnsErr, ok := errors.AsType[*net.DNSError](err); ok {
		if dnsErr.Timeout() {
			return "DNS 解析超时"
		}
		if dnsErr.IsNotFound {
			return "DNS 解析失败（域名不存在）"
		}
		return "DNS 解析失败"
	}
	if ne, ok := errors.AsType[net.Error](err); ok && ne.Timeout() {
		return "请求超时"
	}
	if isPermanentTLSErr(err) {
		return errTLSVerify.Error()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "连接被对端关闭"
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		return errno.Error()
	}
	return "网络请求失败"
}

// Read one extra byte so callers can distinguish a full response from a truncated one.
func readResponse(client *http.Client, req *http.Request, limit int64) (*http.Response, []byte, error) {
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	return resp, data, err
}

// URLs may contain tickets or notification keys. Only return safe diagnostics.
func requestFailure(ctx context.Context, err error) (error, bool) {
	if ctx.Err() != nil {
		return ctx.Err(), false
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled, false
	}
	if isPermanentTLSErr(err) {
		return errTLSVerify, false
	}
	return errors.New(safeNetErr(err)), true
}

func retryRequest(ctx context.Context, attempts int, request func() (error, bool)) error {
	for i := 0; ; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err, retry := request()
		if !retry || i+1 == attempts {
			return err
		}
		if err := sleepCtx(ctx, time.Second<<i); err != nil {
			return err
		}
	}
}
