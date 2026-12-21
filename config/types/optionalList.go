package config

// IntList and StringList are lists where unset and empty mean different
// things: unset (nil) takes the default, an explicit empty list turns the
// feature off. They keep "[]" when the config is written back, which a
// plain slice with omitempty drops, and they encode unset as JSON null.

// IntList is an optional list of ints.
type IntList []int

// IsZero reports whether the list is unset, for yaml's omitempty.
func (l IntList) IsZero() bool { return l == nil }

// StringList is an optional list of strings.
type StringList []string

// IsZero reports whether the list is unset, for yaml's omitempty.
func (l StringList) IsZero() bool { return l == nil }
