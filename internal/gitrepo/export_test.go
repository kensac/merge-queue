package gitrepo

import "context"

// Run is run, for the tests of a stopped git command.
func (g *Repository) Run(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return g.run(ctx, dir, env, args...)
}
