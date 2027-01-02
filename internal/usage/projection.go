package usage

import (
	"fmt"
	"iter"
	"slices"
)

// NativeCount declares one Protocol-native token count of U. Its name is also
// the storage JSON key, the Usage report metric name and the report wire key.
// Its path locates the count inside the provider's usage object, with a dot
// separating a detail container from the count within it. A required count
// must be reported by every qualifying completion. The semantic meaning of the
// count stays documented beside its Go field; a declaration carries no SQL,
// pricing formula or cross-count validation.
type NativeCount[U Usage] struct {
	spec CountSpec
	get  func(U) (int64, bool)
	set  func(*U, int64)
}

// Name is the count's storage key, report metric and wire key.
func (c NativeCount[U]) Name() string { return c.spec.Name }

// Path locates the count in the provider's usage object, for example
// "cache_creation.ephemeral_5m_input_tokens".
func (c NativeCount[U]) Path() string { return c.spec.Path }

// Required reports whether every qualifying completion must report the count.
func (c NativeCount[U]) Required() bool { return c.spec.Required }

// Value returns the count carried by native. False means an optional count was
// not reported; a required count is always reported.
func (c NativeCount[U]) Value(native U) (int64, bool) { return c.get(native) }

// Reading by value keeps traversal allocation-free: passing &native through
// an indirect field accessor would make one heap copy per visited count.
func requiredCount[U Usage](role CountRole, name, path string, get func(U) int64, set func(*U, int64)) NativeCount[U] {
	return NativeCount[U]{
		spec: CountSpec{Name: name, Path: path, Required: true, Role: role},
		get:  func(u U) (int64, bool) { return get(u), true },
		set:  set,
	}
}

func optionalCount[U Usage](role CountRole, name, path string, get func(U) *int64, set func(*U, *int64)) NativeCount[U] {
	return NativeCount[U]{
		spec: CountSpec{Name: name, Path: path, Role: role},
		get: func(u U) (int64, bool) {
			if value := get(u); value != nil {
				return *value, true
			}
			return 0, false
		},
		set: func(u *U, value int64) { set(u, &value) },
	}
}

// Projection is one Protocol's complete native count projection in its fixed
// declaration order. It is the only source of that order: any vector with one
// nullable value per count follows it, and consumers build such vectors only by
// iterating All. A Projection is an immutable value that shares its storage.
type Projection[U Usage] struct {
	counts []NativeCount[U]
}

// Len is the number of declared counts.
func (p Projection[U]) Len() int { return len(p.counts) }

// All yields each declared count with its declaration position.
func (p Projection[U]) All() iter.Seq2[int, NativeCount[U]] {
	return slices.All(p.counts)
}

// Usage converts one nullable value per declared count, in declaration order,
// into typed native usage. A nil value is an unreported count. It fails when
// the length is wrong, a required count is unreported or a count is negative.
// The result never aliases values: each reported optional count points to its
// own copy, and every unreported one stays nil.
func (p Projection[U]) Usage(values []*int64) (U, error) {
	var native U
	if len(values) != len(p.counts) {
		return native, fmt.Errorf("got %d native counts, want %d", len(values), len(p.counts))
	}
	for index, count := range p.counts {
		value := values[index]
		if value == nil {
			if count.Required() {
				var zero U
				return zero, fmt.Errorf("required native count %s is unreported", count.Name())
			}
			continue
		}
		if *value < 0 {
			var zero U
			return zero, fmt.Errorf("negative native count %s", count.Name())
		}
		count.set(&native, *value)
	}
	return native, nil
}

// MessagesProjection is the frozen seven-count Messages projection.
func MessagesProjection() Projection[MessagesUsage] { return messagesProjection }

// ResponsesProjection is the frozen six-count Responses projection.
func ResponsesProjection() Projection[ResponsesUsage] { return responsesProjection }

var messagesProjection = Projection[MessagesUsage]{counts: []NativeCount[MessagesUsage]{
	requiredCount(RoleInput, "input_tokens", "input_tokens",
		func(u MessagesUsage) int64 { return u.InputTokens }, func(u *MessagesUsage, v int64) { u.InputTokens = v }),
	requiredCount(RoleOutput, "output_tokens", "output_tokens",
		func(u MessagesUsage) int64 { return u.OutputTokens }, func(u *MessagesUsage, v int64) { u.OutputTokens = v }),
	optionalCount(RoleCacheWrite, "cache_creation_input_tokens", "cache_creation_input_tokens",
		func(u MessagesUsage) *int64 { return u.CacheCreationInputTokens }, func(u *MessagesUsage, v *int64) { u.CacheCreationInputTokens = v }),
	optionalCount(RoleCacheRead, "cache_read_input_tokens", "cache_read_input_tokens",
		func(u MessagesUsage) *int64 { return u.CacheReadInputTokens }, func(u *MessagesUsage, v *int64) { u.CacheReadInputTokens = v }),
	optionalCount(RoleDetail, "ephemeral_5m_input_tokens", "cache_creation.ephemeral_5m_input_tokens",
		func(u MessagesUsage) *int64 { return u.Ephemeral5mInputTokens }, func(u *MessagesUsage, v *int64) { u.Ephemeral5mInputTokens = v }),
	optionalCount(RoleDetail, "ephemeral_1h_input_tokens", "cache_creation.ephemeral_1h_input_tokens",
		func(u MessagesUsage) *int64 { return u.Ephemeral1hInputTokens }, func(u *MessagesUsage, v *int64) { u.Ephemeral1hInputTokens = v }),
	optionalCount(RoleDetail, "thinking_tokens", "output_tokens_details.thinking_tokens",
		func(u MessagesUsage) *int64 { return u.ThinkingTokens }, func(u *MessagesUsage, v *int64) { u.ThinkingTokens = v }),
}}

var responsesProjection = Projection[ResponsesUsage]{counts: []NativeCount[ResponsesUsage]{
	requiredCount(RoleInput, "input_tokens", "input_tokens",
		func(u ResponsesUsage) int64 { return u.InputTokens }, func(u *ResponsesUsage, v int64) { u.InputTokens = v }),
	requiredCount(RoleOutput, "output_tokens", "output_tokens",
		func(u ResponsesUsage) int64 { return u.OutputTokens }, func(u *ResponsesUsage, v int64) { u.OutputTokens = v }),
	optionalCount(RoleCacheRead, "cached_tokens", "input_tokens_details.cached_tokens",
		func(u ResponsesUsage) *int64 { return u.CachedTokens }, func(u *ResponsesUsage, v *int64) { u.CachedTokens = v }),
	optionalCount(RoleCacheWrite, "cache_write_tokens", "input_tokens_details.cache_write_tokens",
		func(u ResponsesUsage) *int64 { return u.CacheWriteTokens }, func(u *ResponsesUsage, v *int64) { u.CacheWriteTokens = v }),
	optionalCount(RoleDetail, "reasoning_tokens", "output_tokens_details.reasoning_tokens",
		func(u ResponsesUsage) *int64 { return u.ReasoningTokens }, func(u *ResponsesUsage, v *int64) { u.ReasoningTokens = v }),
	optionalCount(RoleDetail, "total_tokens", "total_tokens",
		func(u ResponsesUsage) *int64 { return u.TotalTokens }, func(u *ResponsesUsage, v *int64) { u.TotalTokens = v }),
}}
