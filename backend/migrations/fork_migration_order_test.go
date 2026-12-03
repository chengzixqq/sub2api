package migrations

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestForkMigrationOrder(t *testing.T) {
	files, err := fs.Glob(FS, "*.sql")
	require.NoError(t, err)
	next := 1
	name := regexp.MustCompile("^fork_[0-9]{4}_[a-z0-9_]+[.]sql$")
	for _, f := range files {
		if strings.HasPrefix(f, "fork_") {
			require.Regexp(t, name, f)
			require.True(t, strings.HasPrefix(f, fmt.Sprintf("fork_%04d_", next)), f)
			next++
		} else {
			require.Equal(t, 1, next, f)
		}
	}
	require.Greater(t, next, 1)
}
