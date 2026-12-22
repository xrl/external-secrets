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
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/1password/onepassword-sdk-go"
	"github.com/spf13/pflag"
	corev1 "k8s.io/api/core/v1"
	ctrl "sigs.k8s.io/controller-runtime"

	esv1 "github.com/external-secrets/external-secrets/apis/externalsecrets/v1"
	"github.com/external-secrets/external-secrets/runtime/feature"
)

const (
	// wasmTrap starts every error of a guest that trapped. The SDK flattens errors
	// to text, so there is no type to match. A failed request reads "(recovered by
	// wazero)" instead: it leaks guest stack, but the core still serves calls.
	wasmTrap = "wasm error: "

	// coreReplaceInterval bounds how often clients that already authenticated are
	// thrown away, because signing in again spends the account's daily request cap.
	coreReplaceInterval = 30 * time.Minute
)

var log = ctrl.Log.WithName("provider").WithName("onepasswordsdk")

type sdkClientRuntime interface {
	NewClient(context.Context, ...onepassword.ClientOption) (*onepassword.Client, error)
	Close(context.Context) error
}

type sdkRuntime struct {
	// Flags are fixed before Prepare and before any reconciler is started.
	directory string
	mu        sync.RWMutex
	owner     sdkClientRuntime

	generation    int       // counts replaced cores
	authenticated bool      // a client signed in on the current core
	replacedAt    time.Time // last time authenticated clients were thrown away
}

// The controller owner lives until its core breaks or the process exits: manager
// shutdown can time out while reconcilers still hold clients. Never close it from
// SecretsClient.Close.
var controllerRuntime sdkRuntime

func init() {
	flags := pflag.NewFlagSet("onepassword-sdk", pflag.ExitOnError)
	flags.StringVar(
		&controllerRuntime.directory,
		"onepassword-sdk-cache-dir",
		"",
		"Trusted read-only 1Password SDK compilation cache; requires a cache hit at startup. Empty retains default SDK behavior.",
	)
	feature.Register(feature.Feature{Flags: flags, Prepare: controllerRuntime.prepare})
}

func (r *sdkRuntime) prepare(ctx context.Context) error {
	if r.directory == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.owner != nil {
		return nil
	}
	owner, err := r.open(ctx)
	if err != nil {
		return err
	}
	r.owner = owner
	return nil
}

func (r *sdkRuntime) open(ctx context.Context) (*onepassword.Runtime, error) {
	var options []onepassword.RuntimeOption
	if r.directory != "" {
		options = append(options, onepassword.WithCompilationCache(r.directory, onepassword.CompilationCacheRequireHit))
	}
	owner, err := onepassword.NewRuntime(options...)
	if err != nil {
		return nil, err
	}
	if err := owner.Prepare(ctx); err != nil {
		return nil, fmt.Errorf("prepare 1Password SDK core: %w", errors.Join(err, owner.Close(context.Background())))
	}
	return owner, nil
}

func (r *sdkRuntime) currentGeneration() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.generation
}

// newClient also returns the generation of the core the client lives on.
func (r *sdkRuntime) newClient(ctx context.Context, options ...onepassword.ClientOption) (*onepassword.Client, int, error) {
	r.mu.RLock()
	owner, generation := r.owner, r.generation
	r.mu.RUnlock()
	create := onepassword.NewClient
	switch {
	case owner != nil:
		create = owner.NewClient
	case r.directory != "":
		return nil, generation, errors.New("1Password SDK cache is configured but runtime is not prepared")
	}
	c, err := create(ctx, options...)
	if err != nil {
		return nil, generation, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation == generation {
		r.authenticated = true
	}
	return c, generation, nil
}

// replaceIfBroken replaces the core of the given generation if err is a guest
// trap. All clients share that core, so a new client on it would trap as well.
// Of several callers that hit the same broken core only the first replaces it.
func (r *sdkRuntime) replaceIfBroken(ctx context.Context, generation int, err error) {
	if err == nil || !strings.Contains(err.Error(), wasmTrap) {
		return
	}
	broken, err := r.replace(context.WithoutCancel(ctx), generation)
	if err == nil && broken != nil {
		// Waits for calls still queued on the broken core, so not under the lock.
		err = broken.Close(context.WithoutCancel(ctx))
	}
	if err != nil {
		log.Error(err, "failed to replace the broken 1Password SDK core")
	}
}

func (r *sdkRuntime) replace(ctx context.Context, generation int) (sdkClientRuntime, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != generation || r.authenticated && time.Since(r.replacedAt) < coreReplaceInterval {
		return nil, nil
	}
	owner, err := r.open(ctx)
	if err != nil {
		return nil, err
	}
	broken := r.owner
	if r.authenticated {
		r.replacedAt = time.Now()
	}
	r.owner, r.authenticated = owner, false
	r.generation++
	log.Info("replaced the broken 1Password SDK core", "generation", r.generation)
	return broken, nil
}

// recoveringClient reports the errors of a cached client to the runtime that
// owns its core.
type recoveringClient struct {
	esv1.SecretsClient
	runtime    *sdkRuntime
	generation int
}

func (c *recoveringClient) GetSecret(ctx context.Context, ref esv1.ExternalSecretDataRemoteRef) ([]byte, error) {
	value, err := c.SecretsClient.GetSecret(ctx, ref)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return value, err
}

func (c *recoveringClient) GetSecretMap(ctx context.Context, ref esv1.ExternalSecretDataRemoteRef) (map[string][]byte, error) {
	values, err := c.SecretsClient.GetSecretMap(ctx, ref)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return values, err
}

func (c *recoveringClient) GetAllSecrets(ctx context.Context, ref esv1.ExternalSecretFind) (map[string][]byte, error) {
	values, err := c.SecretsClient.GetAllSecrets(ctx, ref)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return values, err
}

func (c *recoveringClient) PushSecret(ctx context.Context, secret *corev1.Secret, data esv1.PushSecretData) error {
	err := c.SecretsClient.PushSecret(ctx, secret, data)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return err
}

func (c *recoveringClient) DeleteSecret(ctx context.Context, ref esv1.PushSecretRemoteRef) error {
	err := c.SecretsClient.DeleteSecret(ctx, ref)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return err
}

func (c *recoveringClient) SecretExists(ctx context.Context, ref esv1.PushSecretRemoteRef) (bool, error) {
	exists, err := c.SecretsClient.SecretExists(ctx, ref)
	c.runtime.replaceIfBroken(ctx, c.generation, err)
	return exists, err
}

// PrepareCompilationCache loads the same original SDK core and configuration as
// the controller, without creating clients, reading credentials or using Kubernetes.
// The standalone caller owns the runtime and always closes it before returning.
func PrepareCompilationCache(ctx context.Context, directory string, mode onepassword.CompilationCacheMode) (err error) {
	owner, err := onepassword.NewRuntime(onepassword.WithCompilationCache(directory, mode))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, owner.Close(context.Background())) }()
	return owner.Prepare(ctx)
}
