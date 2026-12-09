package hsm_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/OmniTrustILM/appliance-ng/internal/hsm"
)

func TestHealthTokensReadsTheProfilesComponent(t *testing.T) {
	code, body := http.StatusOK, ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/health" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	defer server.Close()
	var forwarded string
	tokens := hsm.HealthTokens{Forward: func(_ context.Context, namespace, pod string, port int) (string, func(), error) {
		forwarded = namespace + "/" + pod
		if port != 8080 {
			t.Errorf("forwarded port %d, want the provider's 8080", port)
		}
		return server.URL, func() {}, nil
	}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: hsm.Namespace, Name: "hsm-yubi-1-abc"}}

	for _, tc := range []struct {
		code       int
		body, want string
	}{
		{http.StatusOK, `{"status":"UP","components":{"yubi-1":{"status":"UP"},"liveness":{"status":"UP"}}}`, "UP"},
		{http.StatusServiceUnavailable, `{"status":"DOWN","components":{"yubi-1":{"status":"DOWN","details":{"error":"The PKCS#11 broker publishes no route to a token."}}}}`, "DOWN"},
		{http.StatusOK, `{"status":"UP","components":{"other":{"status":"UP"}}}`, ""},
	} {
		code, body = tc.code, tc.body
		got, err := tokens.Token(context.Background(), pod, "yubi-1")
		if err != nil || got != tc.want {
			t.Errorf("token of %s = %q, %v; want %q", tc.body, got, err, tc.want)
		}
	}
	if forwarded != "ilm-hsm/hsm-yubi-1-abc" {
		t.Errorf("forwarded to %s, want the pod", forwarded)
	}

	code, body = http.StatusInternalServerError, "oops"
	if got, err := tokens.Token(context.Background(), pod, "yubi-1"); err == nil {
		t.Errorf("token of a failed answer = %q, want an error", got)
	}
	code, body = http.StatusOK, "not json"
	if got, err := tokens.Token(context.Background(), pod, "yubi-1"); err == nil {
		t.Errorf("token of an undecodable answer = %q, want an error", got)
	}
	closed := hsm.HealthTokens{Forward: func(context.Context, string, string, int) (string, func(), error) {
		return "http://127.0.0.1:1", func() {}, nil
	}}
	if _, err := closed.Token(context.Background(), pod, "yubi-1"); err == nil {
		t.Error("want the error of a provider that does not answer")
	}
	failing := hsm.HealthTokens{Forward: func(context.Context, string, string, int) (string, func(), error) {
		return "", nil, errors.New("no forward")
	}}
	if _, err := failing.Token(context.Background(), pod, "yubi-1"); err == nil {
		t.Error("want the forward's error")
	}
}
