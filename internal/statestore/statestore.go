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
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kensac/merge-queue/v2/internal/domain"
	"github.com/kensac/merge-queue/v2/internal/githubapi"
)

// regularFileMode is git's mode for a file that is not executable, as a tree
// entry names it.
const regularFileMode = "100644"

// ErrConflict is a write based on a state another run has since replaced.
var ErrConflict = errors.New("the state changed under this reconcile")

// Memory is a store in memory, for tests. (A dry run reads the state branch
// and does not save.)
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
	payload, err := b.read(ctx)
	if err != nil {
		return nil, "", err
	}
	if payload.SHA == "" {
		return domain.NewState(), "", nil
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

// read is the state file as GitHub holds it now, or the zero contents when
// the branch or the file is not there.
func (b *Branch) read(ctx context.Context) (contents, error) {
	var payload contents
	err := b.API.Get(ctx, b.contentsPath()+"?ref="+url.QueryEscape(string(b.Branch)), &payload)
	if githubapi.StatusOf(err) == http.StatusNotFound {
		return contents{}, nil
	}
	return payload, err
}

// blobSHA is the id git gives content as a blob, which is the version GitHub
// reports for a state file holding it. SHA-1 is git's object id here, on a
// repository of GitHub's; nothing secret rests on it.
func blobSHA(content []byte) string {
	object := append(fmt.Appendf(nil, "blob %d\x00", len(content)), content...)
	id := sha1.Sum(object)
	return hex.EncodeToString(id[:])
}

// contentsPath is the state file's path in the contents API. The path is
// configuration, so each of its segments is escaped: a space, a # or a ?
// in it would otherwise end or break the request path.
func (b *Branch) contentsPath() string {
	segments := strings.Split(b.Path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return b.API.Repo("/contents/" + strings.Join(segments, "/"))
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

// Save implements the port. A state that encodes to the very file it was
// read from is not written again: the write would only spend a request and
// put an empty commit on the state branch, once per reconcile of an idle
// queue. The version is the file's blob id, so no request is needed to know.
func (b *Branch) Save(ctx context.Context, state *domain.State, version, message string) (string, error) {
	content, err := state.Encode()
	if err != nil {
		return "", err
	}
	if version == blobSHA(content) {
		return version, nil
	}
	if version == "" {
		return b.create(ctx, content, message)
	}
	return b.put(ctx, content, version, message)
}

// create writes the first state file: onto the state branch when it is there
// without one (made by hand, or holding the file at another path), and as a
// new orphan branch when it is not.
func (b *Branch) create(ctx context.Context, content []byte, message string) (string, error) {
	err := b.API.Get(ctx, b.API.Repo("/git/ref/heads/"+githubapi.Quote(string(b.Branch))), nil)
	if err == nil {
		// With no blob named, GitHub refuses the write if the file has
		// appeared since this reconcile read none.
		return b.put(ctx, content, "", message)
	}
	if githubapi.StatusOf(err) != http.StatusNotFound {
		return "", fmt.Errorf("reading the state branch %s: %w", b.Branch, err)
	}
	if err := b.createBranch(ctx, content, message); err != nil {
		return "", err
	}
	// Not read back: a read racing the new ref may not find it, and one that
	// fails would report a save that succeeded as failed.
	return blobSHA(content), nil
}

// put writes the state file over the blob version, or as a new file when
// version is "".
func (b *Branch) put(ctx context.Context, content []byte, version, message string) (string, error) {
	request := map[string]any{
		"message": message,
		"content": base64.StdEncoding.EncodeToString(content),
		"branch":  string(b.Branch),
	}
	if version != "" {
		request["sha"] = version
	}
	var payload struct {
		Content contents `json:"content"`
	}
	err := b.API.Put(ctx, b.contentsPath(), request, &payload)
	if status := githubapi.StatusOf(err); status == http.StatusConflict || status == http.StatusUnprocessableEntity {
		return b.refused(ctx, content, version, err)
	}
	if err != nil {
		return "", err
	}
	return payload.Content.SHA, nil
}

// refused settles a write of content over version that GitHub refused, by
// reading the file again.
//
// The write may have been applied and its answer lost: it is then sent again
// naming a blob it has already replaced. The file holding content says so,
// and the write is saved. Otherwise GitHub answers a lost race and a write it
// will not take (a ruleset covering the state branch, a path it does not
// accept) with the same statuses: only another blob in the file's place says
// another reconcile wrote first. Anything else is reported as GitHub put it,
// and a failed look is dropped for the same reason.
func (b *Branch) refused(ctx context.Context, content []byte, version string, refusal error) (string, error) {
	current, err := b.read(ctx)
	switch written := blobSHA(content); {
	case err == nil && current.SHA == written:
		return written, nil
	case err == nil && current.SHA != version:
		return "", fmt.Errorf("%w: %w", ErrConflict, refusal)
	}
	return "", fmt.Errorf("writing the state file on %s: %w", b.Branch, refusal)
}

// createBranch creates the state branch as an orphan holding only the state
// file. A tree or commit made twice is only an object nothing points to, so
// those POSTs are sent again after a 5xx; the ref's is not.
func (b *Branch) createBranch(ctx context.Context, content []byte, message string) error {
	var tree, commit struct {
		SHA string `json:"sha"`
	}
	err := b.API.PostIdempotent(ctx, b.API.Repo("/git/trees"), map[string]any{
		"tree": []map[string]string{{"path": b.Path, "mode": regularFileMode, "type": "blob", "content": string(content)}},
	}, &tree)
	if err != nil {
		return err
	}
	err = b.API.PostIdempotent(ctx, b.API.Repo("/git/commits"), map[string]any{
		"message": message, "tree": tree.SHA, "parents": []string{},
	}, &commit)
	if err != nil {
		return err
	}
	err = b.API.Post(ctx, b.API.Repo("/git/refs"), map[string]string{
		"ref": "refs/heads/" + string(b.Branch), "sha": commit.SHA,
	}, nil)
	if err == nil {
		return nil
	}
	// GitHub refuses a branch that already exists and a name it does not
	// take alike. Only a state file on the branch now says another
	// reconcile made it first. A failed look is dropped: GitHub's refusal is
	// what went wrong, and the error worth reporting.
	if githubapi.StatusOf(err) == http.StatusUnprocessableEntity {
		if _, version, loadErr := b.Load(ctx); loadErr == nil && version != "" {
			return fmt.Errorf("%w: another reconcile created the state branch", ErrConflict)
		}
	}
	return fmt.Errorf("creating the state branch %s: %w", b.Branch, err)
}
