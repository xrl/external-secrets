/*
Copyright © The ESO Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    https://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package onepasswordsdk

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/1password/onepassword-sdk-go"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	esv1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	esmeta "github.com/external-secrets/external-secrets/apis/meta/v1"
)

// unreachableTransport fails every request the way a DNS outage does.
type unreachableTransport struct{ requests int }

func (u *unreachableTransport) RoundTrip(*http.Request) (*http.Response, error) {
	u.requests++
	return nil, errors.New("synthetic lookup failure")
}

// syntheticToken is well formed enough for the core to start signing in, but
// its random key material belongs to no account.
func syntheticToken(t *testing.T) string {
	t.Helper()
	random := func(size int) string {
		b := make([]byte, size)
		_, err := rand.Read(b)
		require.NoError(t, err)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	token, err := json.Marshal(map[string]any{
		"signInAddress":  "my.1password.com",
		"email":          "synthetic@example.com",
		"secretKey":      "A3-AAAAAA-AAAAAA-AAAAA-AAAAA-AAAAA-AAAAA",
		"srpX":           strings.Repeat("ab", 32),
		"muk":            map[string]any{"alg": "A256GCM", "ext": true, "k": random(32), "key_ops": []string{"encrypt", "decrypt"}, "kty": "oct", "kid": "mp"},
		"userAuth":       map[string]any{"method": "SRPg-4096", "alg": "PBES2g-HS256", "iterations": 100000, "salt": random(16)},
		"throttleSecret": map[string]any{"seed": strings.Repeat("cd", 32), "uuid": strings.Repeat("A", 26)},
		"deviceUuid":     strings.Repeat("a", 26),
	})
	require.NoError(t, err)
	return "ops_" + base64.RawURLEncoding.EncodeToString(token)
}

func recoveryStore(t *testing.T, token string) (*esv1.SecretStore, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(scheme))
	kube := fake.NewClientBuilder().WithScheme(scheme).WithObjects(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "test-token", Namespace: "test"},
		Data:       map[string][]byte{"token": []byte(token)},
	}).Build()
	return &esv1.SecretStore{
		TypeMeta:   metav1.TypeMeta{Kind: "SecretStore"},
		ObjectMeta: metav1.ObjectMeta{Name: "store", Namespace: "test", ResourceVersion: "1"},
		Spec: esv1.SecretStoreSpec{Provider: &esv1.SecretStoreProvider{OnePasswordSDK: &esv1.OnePasswordSDKProvider{
			Vault: "vault",
			Auth:  &esv1.OnePasswordSDKAuth{ServiceAccountSecretRef: esmeta.SecretKeySelector{Name: "test-token", Key: "token"}},
		}}},
	}, kube
}

// TestBrokenCoreIsReplaced corrupts the shipping core for real: every failed
// request panics in Extism's http_request and leaks guest stack until calls trap.
func TestBrokenCoreIsReplaced(t *testing.T) {
	transport := &unreachableTransport{}
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })

	directory := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, PrepareCompilationCache(t.Context(), directory, onepassword.CompilationCacheReadWrite))
	for name, state := range map[string]*sdkRuntime{
		"process-wide core":   {},
		"require-hit runtime": {directory: directory},
	} {
		t.Run(name, func(t *testing.T) {
			require.NoError(t, state.prepare(t.Context()))
			p := NewProvider().(*Provider)
			p.runtime = state
			store, kube := recoveryStore(t, syntheticToken(t))

			call := func() error {
				_, err := p.NewClient(t.Context(), store, kube, "test")
				require.Error(t, err)
				return err
			}

			failures := 0
			for !strings.Contains(call().Error(), wasmTrap) {
				failures++
				require.Less(t, failures, 100, "the outage no longer corrupts the core; this test proves nothing")
			}
			t.Logf("the core trapped after %d failed requests", failures)
			for range 3 {
				before := transport.requests
				require.ErrorContains(t, call(), "synthetic lookup failure", "the core that trapped must have been replaced")
				require.Greater(t, transport.requests, before)
			}
		})
	}
}

func TestCoreReplacementPolicy(t *testing.T) {
	transport := &unreachableTransport{}
	original := http.DefaultTransport
	http.DefaultTransport = transport
	t.Cleanup(func() { http.DefaultTransport = original })

	directory := filepath.Join(t.TempDir(), "cache")
	require.NoError(t, PrepareCompilationCache(t.Context(), directory, onepassword.CompilationCacheReadWrite))
	api := &fakeClient{listAllResult: []onepassword.VaultOverview{{ID: "vault-id", Title: "vault"}}}
	signedIn := func() *recordingRuntime {
		return &recordingRuntime{client: &onepassword.Client{SecretsAPI: api, VaultsAPI: api}}
	}
	owner := signedIn()
	state := &sdkRuntime{directory: directory, owner: owner}
	p := NewProvider().(*Provider)
	p.runtime = state
	store, kube := recoveryStore(t, syntheticToken(t))
	ref := esv1.ExternalSecretDataRemoteRef{Key: "item/field"}
	trap := errors.New("wasm error: out of bounds memory access\nwasm stack trace:\n\tinvoke() i32")

	cached, err := p.NewClient(t.Context(), store, kube, "test")
	require.NoError(t, err)
	for _, ordinary := range []string{
		"item not found",
		"invalid service account token",
		"rate limit exceeded",
		"lookup failed: server misbehaving (recovered by wazero)\nwasm stack trace:\n\thttp_request",
	} {
		api.resolveError = errors.New(ordinary)
		_, err = cached.GetSecret(t.Context(), ref)
		require.EqualError(t, err, ordinary)
	}
	require.Zero(t, state.currentGeneration(), "an ordinary error must keep the client")

	api.resolveError = trap
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { _, _ = cached.GetSecret(t.Context(), ref) })
	}
	wg.Wait()
	require.Equal(t, 1, state.currentGeneration(), "concurrent failures must replace the core once")
	require.Equal(t, 1, owner.closes, "the broken core must be released")
	require.Equal(t, 1, owner.calls)
	_, err = p.NewClient(t.Context(), store, kube, "test")
	require.ErrorContains(t, err, "synthetic lookup failure", "the next client must live on the new core")
	require.Equal(t, 1, transport.requests)

	// A trap that comes back right after signing in again must not sign in on every reconcile.
	owner = signedIn()
	state.owner = owner
	cached, err = p.NewClient(t.Context(), store, kube, "test")
	require.NoError(t, err)
	for range 5 {
		_, err = cached.GetSecret(t.Context(), ref)
		require.ErrorIs(t, err, trap)
		again, err := p.NewClient(t.Context(), store, kube, "test")
		require.NoError(t, err)
		require.Same(t, cached, again)
	}
	require.Equal(t, 1, state.currentGeneration())
	require.Equal(t, 1, owner.calls)
	state.replacedAt = state.replacedAt.Add(-coreReplaceInterval)
	_, err = cached.GetSecret(t.Context(), ref)
	require.ErrorIs(t, err, trap)
	require.Equal(t, 2, state.currentGeneration())
	require.Equal(t, 1, owner.closes)
}
