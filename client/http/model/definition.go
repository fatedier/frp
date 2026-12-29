package model

import (
	"fmt"
	"strings"
)

type definitionBlock[T any] struct {
	cfg   T
	typ   string
	count int
}

// Callers check the concrete pointer before passing it as a configurer.
func (b *definitionBlock[T]) add(typ string, cfg T) {
	b.cfg = cfg
	b.typ = typ
	b.count++
}

func validateDefinition[T any](
	kind, name, typ, pathName string, isUpdate bool,
	validType func(string) bool, activeBlock func() definitionBlock[T],
) error {
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("%s name is required", kind)
	}
	if !validType(typ) {
		return fmt.Errorf("invalid %s type: %s", kind, typ)
	}
	if isUpdate && pathName != "" && pathName != name {
		return fmt.Errorf("%s name in URL must match name in body", kind)
	}

	b := activeBlock()
	if b.count != 1 {
		return blockCountError(kind)
	}
	if b.typ != typ {
		return fmt.Errorf("%s type block %q does not match type %q", kind, b.typ, typ)
	}
	return nil
}

func blockCountError(kind string) error {
	return fmt.Errorf("exactly one %s type block is required", kind)
}
