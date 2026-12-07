// Package store keeps the queue's state between runs.
//
// One JSON file on a branch of its own, read and written through the contents
// API. A write names the blob it replaces, so two runs that both read the
// same state cannot both write: the second gets a conflict and changes
// nothing. The workflow's concurrency group already keeps runs on Actions to
// one at a time; the compare-and-swap covers a run started by hand alongside
// it.
package store

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"

	"github.com/kensac/merge-queue/internal/github"
	"github.com/kensac/merge-queue/internal/model"
)

// ErrConflict is a write based on a state another run has since replaced.
var ErrConflict = errors.New("the state changed under this run")

// Store loads and saves the state. Version is the opaque token a save must
// name: "" for a state that has never been saved.
type Store interface {
	Load(ctx context.Context) (*model.State, string, error)
	Save(ctx context.Context, state *model.State, version, summary string) (string, error)
}

// Memory is a store in memory, for tests and dry runs.
type Memory struct {
	Data    []byte
	Version int
}

// NewMemory is a memory store holding state, or nothing when state is nil.
func NewMemory(state *model.State) *Memory {
	memory := &Memory{}
	if state != nil {
		memory.Data, _ = state.Encode()
		memory.Version = 1
	}
	return memory
}

// Load implements Store.
func (m *Memory) Load(context.Context) (*model.State, string, error) {
	if m.Data == nil {
		return model.NewState(), "", nil
	}
	state, err := model.Decode(m.Data)
	return state, strconv.Itoa(m.Version), err
}

// Save implements Store.
func (m *Memory) Save(_ context.Context, state *model.State, version, _ string) (string, error) {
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

// Branch is the state file on a branch of the repository.
type Branch struct {
	API    *github.Client
	Branch string
	Path   string
}

type contents struct {
	Content string `json:"content"`
	SHA     string `json:"sha"`
}

// Load implements Store.
func (b *Branch) Load(ctx context.Context) (*model.State, string, error) {
	var payload contents
	err := b.API.Get(ctx, b.API.Repo("/contents/"+b.Path+"?ref="+github.Quote(b.Branch)), &payload)
	if github.StatusOf(err) == 404 {
		return model.NewState(), "", nil
	}
	if err != nil {
		return nil, "", err
	}
	data, err := base64.StdEncoding.DecodeString(stripNewlines(payload.Content))
	if err != nil {
		return nil, "", fmt.Errorf("the state file on %s is not base64: %w", b.Branch, err)
	}
	state, err := model.Decode(data)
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

// Save implements Store.
func (b *Branch) Save(ctx context.Context, state *model.State, version, summary string) (string, error) {
	content, err := state.Encode()
	if err != nil {
		return "", err
	}
	if version == "" {
		if err := b.createBranch(ctx, content, summary); err != nil {
			return "", err
		}
		_, saved, err := b.Load(ctx)
		return saved, err
	}
	var payload struct {
		Content contents `json:"content"`
	}
	err = b.API.Put(ctx, b.API.Repo("/contents/"+b.Path), map[string]any{
		"message": summary,
		"content": base64.StdEncoding.EncodeToString(content),
		"sha":     version,
		"branch":  b.Branch,
	}, &payload)
	if status := github.StatusOf(err); status == 409 || status == 422 {
		return "", fmt.Errorf("%w: %v", ErrConflict, err)
	}
	if err != nil {
		return "", err
	}
	return payload.Content.SHA, nil
}

// createBranch creates the state branch as an orphan holding only the state
// file.
func (b *Branch) createBranch(ctx context.Context, content []byte, summary string) error {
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
		"message": summary, "tree": tree.SHA, "parents": []string{},
	}, &commit)
	if err != nil {
		return err
	}
	err = b.API.Post(ctx, b.API.Repo("/git/refs"), map[string]string{
		"ref": "refs/heads/" + b.Branch, "sha": commit.SHA,
	}, nil)
	if github.StatusOf(err) == 422 {
		return fmt.Errorf("%w: the state branch was created by another run", ErrConflict)
	}
	return err
}
