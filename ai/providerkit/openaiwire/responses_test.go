package openaiwire_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/truvaagents/truva-g3/ai/providerkit/openaiwire"
	"github.com/truvaagents/truva-g3/core"
)

func TestResponsesTextChannels(t *testing.T) {
	const response = `{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"summary"}]},{"type":"message","content":[{"type":"refusal","refusal":"declined"}]}]}`
	const summaryDelta = "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"summary\"}\n\n"
	const refusalDelta = "data: {\"type\":\"response.refusal.delta\",\"delta\":\"declined\"}\n\n"
	const terminal = "data: {\"type\":\"response.completed\",\"response\":" + response + "}\n\n"
	for _, tc := range []struct {
		name     string
		fallback bool
		content  string
		source   core.AIContentSource
	}{
		{"separate", false, "declined", core.AIContentSourceFinal},
		{"fallback", true, "summarydeclined", core.AIContentSourceMixed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			codec, err := openaiwire.NewConfiguredCodec(openaiwire.Config{
				SurfaceVersion: openaiwire.ResponsesSurfaceVersion, ResponsesAPI: true, ReasoningContentFallback: tc.fallback,
			})
			require.NoError(t, err)
			result, err := codec.Decode(strings.NewReader(response))
			require.NoError(t, err)
			require.Equal(t, "declined", result.Response.Content)
			require.Equal(t, "summary", result.Response.ReasoningContent)
			for _, events := range []string{summaryDelta + refusalDelta + terminal, terminal} {
				var content, reasoning strings.Builder
				result, err = codec.DecodeStream(strings.NewReader(events), func(chunk core.StreamChunk) error {
					content.WriteString(chunk.Content)
					reasoning.WriteString(chunk.ReasoningContent)
					return nil
				})
				require.NoError(t, err)
				require.Equal(t, tc.content, content.String())
				require.Equal(t, content.String(), result.Response.Content)
				require.Equal(t, "summary", reasoning.String())
				require.Equal(t, reasoning.String(), result.Response.ReasoningContent)
				require.Equal(t, tc.source, result.Response.ContentSource)
				require.Equal(t, "completed", result.Response.FinishReason)
			}
		})
	}
}

func TestResponsesReconcileReasoningSummaryParts(t *testing.T) {
	const delta = `{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":0,"delta":"fir"}`
	const done = `{"type":"response.reasoning_summary_text.done","output_index":0,"summary_index":0,"text":"first"}`
	const partDone = `{"type":"response.reasoning_summary_part.done","output_index":0,"summary_index":0,"part":{"type":"summary_text","text":"first"}}`
	const second = `{"type":"response.reasoning_summary_text.delta","output_index":0,"summary_index":1,"delta":" second"}`
	const other = `{"type":"response.reasoning_summary_text.delta","output_index":2,"summary_index":0,"delta":" third"}`
	const itemDone = `{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","summary":[{"type":"summary_text","text":"first"},{"type":"summary_text","text":" second"}]}}`
	const end = `{"type":"response.completed","response":{"status":"completed"}}`
	const full = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"first"}]}]}}`
	const conflict = `{"type":"response.completed","response":{"status":"completed","output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"other"}]}]}}`
	for _, fallback := range []bool{false, true} {
		codec, err := openaiwire.NewConfiguredCodec(openaiwire.Config{
			SurfaceVersion: openaiwire.ResponsesSurfaceVersion, ResponsesAPI: true, ReasoningContentFallback: fallback,
		})
		require.NoError(t, err)
		for _, tc := range []struct {
			name           string
			events, chunks []string
			err            error
		}{
			{"duplicate snapshots", []string{delta, done, partDone, full}, []string{"fir", "st"}, nil},
			{"terminal fills prefix", []string{delta, full}, []string{"fir", "st"}, nil},
			{"terminal extends completed prefix", []string{delta, strings.Replace(done, "first", "fir", 1), full}, []string{"fir", "st"}, nil},
			{"part supplies full text", []string{partDone, end}, []string{"first"}, nil},
			{"order across items and parts", []string{delta, second, other, itemDone, end}, []string{"fir", "st second third"}, nil},
			{"contradictory terminal", []string{delta, conflict}, []string{"fir"}, core.ErrStreamPartiallyCompleted},
			{"contradictory done", []string{delta, strings.Replace(done, "first", "other", 1), end}, []string{"fir"}, core.ErrStreamPartiallyCompleted},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var chunks []string
				terminals := 0
				input := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
				result, err := codec.DecodeStream(strings.NewReader(input), func(chunk core.StreamChunk) error {
					if chunk.Delta {
						chunks = append(chunks, chunk.ReasoningContent)
						if fallback {
							require.Equal(t, chunk.ReasoningContent, chunk.Content)
						} else {
							require.Empty(t, chunk.Content)
						}
					} else {
						terminals++
					}
					return nil
				})
				require.ErrorIs(t, err, tc.err)
				require.Equal(t, tc.chunks, chunks)
				require.Equal(t, strings.Join(tc.chunks, ""), result.Response.ReasoningContent)
				require.Equal(t, tc.err == nil, terminals == 1)
				if fallback {
					require.Equal(t, result.Response.ReasoningContent, result.Response.Content)
				} else {
					require.Empty(t, result.Response.Content)
				}
			})
		}
	}
}

func TestResponsesProtocolRequiresExplicitSelection(t *testing.T) {
	version := openaiwire.ResponsesSurfaceVersion
	chat, err := openaiwire.NewCodec(version)
	require.NoError(t, err)
	responses, err := openaiwire.NewConfiguredCodec(openaiwire.Config{SurfaceVersion: version, ResponsesAPI: true})
	require.NoError(t, err)
	request := core.NewAIRequest("prompt", "protocol-contract")
	draft, err := chat.BuildDraft(request, "gpt-6.2-sol", false)
	require.NoError(t, err)
	require.Equal(t, "chat-completions", draft.Info().Surface)
	_, err = responses.Encode(draft)
	require.Error(t, err)
}

func TestResponsesExcludeCommentaryFromAnswer(t *testing.T) {
	codec, err := openaiwire.NewConfiguredCodec(openaiwire.Config{
		SurfaceVersion: openaiwire.ResponsesSurfaceVersion, ResponsesAPI: true,
	})
	require.NoError(t, err)
	const answer = `{"city":"Kyoto"}`
	const response = `{"status":"completed","output":[` +
		`{"id":"progress","type":"message","phase":"commentary","content":[{"type":"output_text","text":"Checking. "}]},` +
		`{"id":"answer","type":"message","phase":"final_answer","content":[{"type":"output_text","text":"{\"city\":\"Kyoto\"}"}]}]}`
	result, err := codec.Decode(strings.NewReader(response))
	require.NoError(t, err)
	require.Equal(t, answer, result.Response.Content)

	const progress = `{"type":"response.output_text.delta","item_id":"progress","delta":"Checking. "}`
	const final = `{"type":"response.output_text.delta","item_id":"answer","delta":"{\"city\":\"Kyoto\"}"}`
	const terminal = `{"type":"response.completed","response":` + response + `}`
	for _, tc := range []struct {
		name   string
		events []string
	}{
		{"phase on item creation", []string{
			`{"type":"response.output_item.added","item":{"id":"progress","type":"message","phase":"commentary"}}`,
			progress,
			`{"type":"response.output_item.added","item":{"id":"answer","type":"message","phase":"final_answer"}}`,
			final, terminal,
		}},
		{"phase available at item completion", []string{
			`{"type":"response.output_item.added","item":{"id":"progress","type":"message"}}`,
			progress,
			`{"type":"response.output_item.done","item":{"id":"progress","type":"message","phase":"commentary","content":[{"type":"output_text","text":"Checking. "}]}}`,
			final,
			`{"type":"response.output_item.done","item":{"id":"answer","type":"message","phase":"final_answer","content":[{"type":"output_text","text":"{\"city\":\"Kyoto\"}"}]}}`,
			terminal,
		}},
		{"phase available at terminal snapshot", []string{progress, final, terminal}},
		{"unclassified completed item before terminal phase", []string{
			progress,
			`{"type":"response.output_item.done","item":{"id":"progress","type":"message","content":[{"type":"output_text","text":"Checking. "}]}}`,
			final, terminal,
		}},
		{"final snapshot completes a streamed prefix", []string{
			`{"type":"response.output_item.added","item":{"id":"answer","type":"message","phase":"final_answer"}}`,
			`{"type":"response.output_text.delta","item_id":"answer","delta":"{"}`,
			terminal,
		}},
		{"indexed deltas without item IDs", []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"progress","type":"message","phase":"commentary"}}`,
			`{"type":"response.output_text.delta","output_index":0,"delta":"Checking. "}`,
			terminal,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visible strings.Builder
			events := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
			result, err := codec.DecodeStream(strings.NewReader(events), func(chunk core.StreamChunk) error {
				visible.WriteString(chunk.Content)
				require.Empty(t, chunk.ReasoningContent)
				return nil
			})
			require.NoError(t, err)
			require.Equal(t, answer, visible.String())
			require.Equal(t, answer, result.Response.Content)
			require.Equal(t, "completed", result.Response.FinishReason)
		})
	}
}

func TestResponsesPartialDeliveryAndTerminalEvidence(t *testing.T) {
	codec, err := openaiwire.NewConfiguredCodec(openaiwire.Config{SurfaceVersion: openaiwire.ResponsesSurfaceVersion, ResponsesAPI: true})
	require.NoError(t, err)
	const started = "data: {\"type\":\"response.created\",\"response\":{\"status\":\"in_progress\"}}\n\n"
	const delta = "data: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\"summary\"}\n\n"
	const failure = "data: {\"type\":\"error\",\"code\":\"server_error\"}\n\n"
	const mismatched = "data: {\"type\":\"response.failed\",\"response\":{\"status\":\"completed\"}}\n\n"
	for _, ending := range []string{"", failure, mismatched} {
		calls := 0
		result, err := codec.DecodeStream(strings.NewReader(started+delta+ending), func(chunk core.StreamChunk) error {
			calls++
			require.Equal(t, "summary", chunk.ReasoningContent)
			return nil
		})
		require.ErrorIs(t, err, core.ErrStreamPartiallyCompleted)
		require.Equal(t, 1, calls)
		require.Empty(t, result.Response.FinishReason)
		require.Empty(t, result.Response.Content)
		require.Equal(t, "summary", result.Response.ReasoningContent)
	}
	result, err := codec.DecodeStream(strings.NewReader(started+delta+failure), func(core.StreamChunk) error {
		return errors.New("caller stopped")
	})
	require.NoError(t, err)
	require.Empty(t, result.Response.FinishReason)
	require.Equal(t, "summary", result.Response.ReasoningContent)
}

func TestResponsesReconcileDeliveredText(t *testing.T) {
	codec, err := openaiwire.NewConfiguredCodec(openaiwire.Config{SurfaceVersion: openaiwire.ResponsesSurfaceVersion, ResponsesAPI: true})
	require.NoError(t, err)
	const added = `{"type":"response.output_item.added","item":{"id":"a","type":"message","phase":"final_answer"}}`
	const delta = `{"type":"response.output_text.delta","item_id":"a","delta":"hel"}`
	const done = `{"type":"response.output_item.done","item":{"id":"a","type":"message","content":[{"type":"output_text","text":"hello"}]}}`
	const anonymous = `{"type":"response.output_text.delta","delta":"hello"}`
	const terminal = `{"type":"response.completed","response":{"status":"completed"}}`
	const conflict = `{"type":"response.completed","response":{"status":"completed","output":[{"id":"a","type":"message","content":[{"type":"output_text","text":"different"}]}]}}`
	for _, tc := range []struct {
		name   string
		events []string
		chunks []string
		err    error
	}{
		{"final delta delivered before interruption", []string{added, delta}, []string{"hel"}, core.ErrStreamPartiallyCompleted},
		{"completed item fills the missing suffix once", []string{added, delta, done, terminal}, []string{"hel", "lo"}, nil},
		{"anonymous legacy response without terminal output", []string{anonymous, terminal}, []string{"hello"}, nil},
		{"terminal contradicts visible text", []string{added, delta, conflict}, []string{"hel"}, core.ErrStreamPartiallyCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chunks []string
			var terminals int
			events := "data: " + strings.Join(tc.events, "\n\ndata: ") + "\n\n"
			result, err := codec.DecodeStream(strings.NewReader(events), func(chunk core.StreamChunk) error {
				if chunk.Delta {
					chunks = append(chunks, chunk.Content)
				} else {
					terminals++
				}
				return nil
			})
			require.ErrorIs(t, err, tc.err)
			require.Equal(t, tc.chunks, chunks)
			require.Equal(t, strings.Join(chunks, ""), result.Response.Content)
			require.Equal(t, tc.err == nil, terminals == 1)
		})
	}
}
