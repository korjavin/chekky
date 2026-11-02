//go:build !linux

package storage

import "errors"

func renameExclusive(old, new string) error {
	return errors.New("immutable capture requires Linux no-replace rename")
}
