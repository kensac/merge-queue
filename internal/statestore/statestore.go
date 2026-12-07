// Package statestore is the Store port of internal/executor: it keeps the
// queue's State between reconciles.
//
// One JSON file on a branch of its own, read and written through the contents
// API. A write names the blob it replaces, so two runs that both read the
// same state cannot both write: the second gets a conflict and changes
// nothing. The workflow's concurrency group already keeps reconciles on
// Actions to one at a time; the compare-and-swap covers one started by hand
// alongside it.
package statestore

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
)

// ErrConflict is a write based on a state another run has since replaced.
var ErrConflict = errors.New("the state changed under this reconcile")

// Memory is a store in memory, for tests and dry runs.
type Memory struct {
	Data    []byte
	Version int
}

// NewMemory is a memory store holding state, or nothing when state is nil.
func NewMemory(state *domain.State) *Memory {
	memory := &Memory{}
	if state != nil {
		memory.Data, _ = state.Encode()
		memory.Version = 1
	}
	return memory
}

// Load implements the port.
func (m *Memory) Load(context.Context) (*domain.State, string, error) {
	if m.Data == nil {
		return domain.NewState(), "", nil
	}
	state, err := domain.DecodeState(m.Data)
	return state, strconv.Itoa(m.Version), err
}

// Save implements the port.
func (m *Memory) Save(_ context.Context, state *domain.State, version, _ string) (string, error) {
	current := ""
	if m.Data != nil {
		current = strconv.Itoa(m.Version)
	}
	if version != current {
		return "", fmt.Errorf("%w: from %q to %q", ErrConflict, version, current)
	}
	data, err := state.Encode()
	if err != nil {
		return "", err
	}
	m.Data = data
	m.Version++
	return strconv.Itoa(m.Version), nil
}

// Branch is the state file on the state branch of the repository.
type Branch struct {
	API    *githubapi.Client
	Branch domain.BranchName
	Path   string
}

type contents struct {
	Content string `json:"content"`
	SHA     string `json:"sha"`
}

// Load implements the port.
func (b *Branch) Load(ctx context.Context) (*domain.State, string, error) {
	var payload contents
	err := b.API.Get(ctx, b.API.Repo("/contents/"+b.Path+"?ref="+githubapi.Quote(string(b.Branch))), &payload)
	if githubapi.StatusOf(err) == 404 {
		return domain.NewState(), "", nil
	}
	if err != nil {
		return nil, "", err
	}
	data, err := base64.StdEncoding.DecodeString(stripNewlines(payload.Content))
	if err != nil {
		return nil, "", fmt.Errorf("the state file on %s is not base64: %w", b.Branch, err)
	}
	state, err := domain.DecodeState(data)
	if err != nil {
		return nil, "", err
	}
	return state, payload.SHA, nil
}

func stripNewlines(text string) string {
	out := make([]byte, 0, len(text))
	for i := range len(text) {
		if text[i] != '\n' && text[i] != '\r' {
			out = append(out, text[i])
		}
	}
	return string(out)
}

// Save implements the port.
func (b *Branch) Save(ctx context.Context, state *domain.State, version, message string) (string, error) {
	content, err := state.Encode()
	if err != nil {
		return "", err
	}
	if version == "" {
		if err := b.createBranch(ctx, content, message); err != nil {
			return "", err
		}
		_, saved, err := b.Load(ctx)
		return saved, err
	}
	var payload struct {
		Content contents `json:"content"`
	}
	err = b.API.Put(ctx, b.API.Repo("/contents/"+b.Path), map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"sha":     version,
		"branch":  string(b.Branch),
	}, &payload)
	if status := githubapi.StatusOf(err); status == 409 || status == 422 {
		return "", fmt.Errorf("%w: %w", ErrConflict, err)
	}
	if err != nil {
		return "", err
	}
	return payload.Content.SHA, nil
}

// createBranch creates the state branch as an orphan holding only the state
// file.
func (b *Branch) createBranch(ctx context.Context, content []byte, message string) error {
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	err := b.API.Post(ctx, b.API.Repo("/git/trees"), map[string]any{
		"tree": []map[string]string{{"path": b.Path, "mode": "100644", "type": "blob", "content": string(content)}},
	}, &tree)
	if err != nil {
		return err
	}
	err = b.API.Post(ctx, b.API.Repo("/git/commits"), map[string]any{
		"message": message, "tree": tree.SHA, "parents": []string{},
	}, &commit)
	if err != nil {
		return err
	}
	err = b.API.Post(ctx, b.API.Repo("/git/refs"), map[string]string{
		"ref": "refs/heads/" + string(b.Branch), "sha": commit.SHA,
	}, nil)
	if githubapi.StatusOf(err) == 422 {
		return fmt.Errorf("%w: the state branch was created by another reconcile", ErrConflict)
	}
	return err
}
