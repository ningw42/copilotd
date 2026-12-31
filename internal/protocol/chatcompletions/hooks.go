// Package chatcompletions defines the Chat Completions Shim contract.
package chatcompletions

// Hooks applies to one Chat Completions HTTP request. Nil callbacks do nothing.
type Hooks struct {
	RewriteRequestModel func(string) (string, bool)
}
