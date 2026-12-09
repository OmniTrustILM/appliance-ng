package hsm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
)

const (
	// tokenTimeout bounds one read of the token status; the provider answers its health within seconds.
	tokenTimeout = 15 * time.Second
	// healthLimit bounds the health answer read.
	healthLimit = 1 << 20
)

// HealthTokens reads a profile's token status from the provider's /v2/health, which reports each profile as a
// component: UP while its broker publishes a token, DOWN when it publishes none or cannot be reached. The token
// status endpoint of the provider needs the token instance that Core keeps, so it is not used.
type HealthTokens struct {
	// Forward opens a forward to port of the pod namespace/pod and returns its base URL and the function closing it.
	Forward func(ctx context.Context, namespace, pod string, port int) (string, func(), error)
}

// Token returns the status of profile's component in the health of pod's provider, empty when it has none.
func (h HealthTokens) Token(ctx context.Context, pod *corev1.Pod, profile string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, tokenTimeout)
	defer cancel()
	base, stop, err := h.Forward(ctx, pod.Namespace, pod.Name, providerPort)
	if err != nil {
		return "", err
	}
	defer stop()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/v2/health", nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("read the health of %s: %w", pod.Name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// A DOWN health answers 503 with the same body.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusServiceUnavailable {
		return "", fmt.Errorf("read the health of %s: status %d", pod.Name, resp.StatusCode)
	}
	var health struct {
		Components map[string]struct {
			Status string `json:"status"`
		} `json:"components"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, healthLimit)).Decode(&health); err != nil {
		return "", fmt.Errorf("decode the health of %s: %w", pod.Name, err)
	}
	return health.Components[profile].Status, nil
}
