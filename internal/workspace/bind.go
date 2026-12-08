// Package workspace is the process binding. One process serves one workspace.
// A credential, a schedule or an activity that names another workspace is
// refused before any read. An empty bound id means the caller is a test that
// still proves isolation in the database.
package workspace

import "errors"

// ErrRefused means the process is bound to a different workspace.
var ErrRefused = errors.New("workspace refused")

// Allows returns nil when got is the workspace this process serves and
// ErrRefused otherwise. An unbound process allows every id. A bound process
// allows only that id.
func Allows(bound, got string) error {
	if bound == "" || got == bound {
		return nil
	}
	return ErrRefused
}
