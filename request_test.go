package TuuzNet

import (
	"crypto/tls"
	"net/http"
	"testing"
)

func TestTransportIsolation(t *testing.T) {
	a := Curl{}
	b := Curl{}
	a.newRequest()
	b.newRequest()

	if a.request.transport == b.request.transport {
		t.Fatal("两个请求共享了同一个 transport")
	}

	a.request.SetTLSClient(&tls.Config{InsecureSkipVerify: true})
	b.request.SetTLSClient(&tls.Config{InsecureSkipVerify: false})

	trA := a.request.getTransport().(*http.Transport)
	trB := b.request.getTransport().(*http.Transport)

	if trA.TLSClientConfig == nil || !trA.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("AllowInsecure 没有生效")
	}
	if trB.TLSClientConfig == nil || trB.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("AllowInsecure 污染了另一个请求的 TLS 配置")
	}
}

func TestGetTransportDoesNotMutateSource(t *testing.T) {
	shared := newTransport()
	r := &request{}
	r.Transport(shared)
	r.SetTLSClient(&tls.Config{InsecureSkipVerify: true})
	r.DisableKeepAlives(true)

	tr := r.getTransport().(*http.Transport)
	if !tr.TLSClientConfig.InsecureSkipVerify || !tr.DisableKeepAlives {
		t.Fatal("getTransport 没有应用实例配置")
	}
	if shared.TLSClientConfig != nil || shared.DisableKeepAlives {
		t.Fatal("getTransport 修改了注入的共享 transport")
	}
}
