package course

import ()

// valid returns a row that passes every validation rule. The contract tests
// build their requests from it.
func valid() Course {
	return Course{
		Title:   "a",
		Credits: 1,
	}
}
