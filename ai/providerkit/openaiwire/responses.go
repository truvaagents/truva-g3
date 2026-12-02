package openaiwire

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/truvaagents/truva-g3/ai/internal/openaimodel"
	"github.com/truvaagents/truva-g3/ai/internal/wirevalue"
	"github.com/truvaagents/truva-g3/ai/requestpolicy"
	"github.com/truvaagents/truva-g3/core"
)

func (d *Draft) protectedPaths() []string {
	if d.responsesAPI {
		return []string{"/model", "/input", "/stream", "/store", "/instructions"}
	}
	return protectedPaths()
}

func (d *Draft) caseInsensitivePaths() []string {
	if d.responsesAPI {
		return []string{"/temperature", "/top_p", "/max_output_tokens", "/reasoning", "/text"}
	}
	return caseInsensitivePaths()
}

// Use the shared generation preparation before switching the draft to its
// Responses wire shape. Policies see only the selected endpoint's fields.
func (d *Draft) convertToResponses(generation core.AIGenerationOptions) error {
	body := d.Body()
	for _, field := range []string{"input", "store", "max_output_tokens", "instructions"} {
		if hasKeyFold(body, field) {
			return errors.New("OpenAI Responses input, storage and output budget are owned by the adapter")
		}
	}
	messages, ok := body["messages"].([]map[string]string)
	if !ok || len(messages) == 0 {
		return errors.New("OpenAI Responses input is required")
	}
	for _, message := range messages {
		if message["role"] == "system" {
			// A developer message comes first and is eligible for prompt caching.
			message["role"] = "developer"
		}
	}
	body["input"] = messages
	body["store"] = false
	delete(body, "messages")
	delete(body, "stream_options")
	tokenField := strings.TrimPrefix(tokenLimitPath(d.tokenLimit), "/")
	if value, present := body[tokenField]; present {
		body["max_output_tokens"] = value
		delete(body, tokenField)
	}
	if err := translateResponsesFormat(body, generation.ResponseFormat.Mode); err != nil {
		return err
	}
	// Policy adds its own versioned identity. Classify formats already present
	// in the wire body before policy runs.
	format := responsesFormatIdentity(body)
	d.unversionedFormat = format == ""
	d.profileIdentity += ":output-format=" + format
	for path := range d.explicit {
		target := responsesPath(path)
		if target != path {
			delete(d.explicit, path)
			d.explicit[target] = struct{}{}
		}
	}
	for i := range d.adjustments {
		d.adjustments[i].Path = responsesPath(d.adjustments[i].Path)
	}

	info := d.Info()
	info.Surface = "responses"
	document, err := requestpolicy.NewDocument(requestpolicy.DocumentConfig{
		Info:                 info,
		Body:                 body,
		Headers:              d.Headers(),
		ProtectedPaths:       d.protectedPaths(),
		ProtectedHeaders:     protectedHeaders(d.stream),
		CaseInsensitivePaths: d.caseInsensitivePaths(),
	})
	if err == nil {
		d.Document = document
	}
	return err
}

func responsesFormatIdentity(body map[string]interface{}) string {
	value, present := body["text"]
	if !present {
		return "text"
	}
	text, ok := wirevalue.Object(value)
	if !ok {
		return ""
	}
	value, present = text["format"]
	return openaimodel.OutputFormatIdentity(value, present)
}

func responsesPath(path string) string {
	switch path {
	case "/messages":
		return "/input"
	case "/max_tokens", "/max_completion_tokens":
		return "/max_output_tokens"
	case "/response_format":
		return "/text/format"
	case "/reasoning":
		return "/reasoning/effort"
	default:
		return path
	}
}

func translateResponsesFormat(body map[string]interface{}, mode core.AIParameterMode) error {
	format := foldedStringMap(body, "response_format")
	if removeKeyFold(body, "response_format") && len(format) == 0 {
		return errors.New("OpenAI Responses response_format must be an object")
	}
	if len(format) == 0 && mode == core.AIParameterInherit {
		return nil
	}
	text := foldedStringMap(body, "text")
	if mode != core.AIParameterInherit {
		removeKeyFold(text, "format")
	}
	if len(format) != 0 {
		if format["type"] == "json_schema" {
			schema, ok := stringMap(format["json_schema"])
			if !ok {
				return errors.New("OpenAI Responses JSON Schema requires a json_schema object")
			}
			format = schema
			format["type"] = "json_schema"
		}
		text["format"] = format
	}
	removeKeyFold(body, "text")
	if len(text) != 0 {
		body["text"] = text
	}
	return nil
}

func (d *Draft) validateResponses() error {
	model, _ := d.Get("/model")
	input, _ := d.Get("/input")
	store, _ := d.Get("/store")
	stream, streaming := d.Get("/stream")
	if model != d.wireModel || !hasMessages(input) || store != false ||
		(d.stream && stream != true) || (!d.stream && streaming) {
		return errors.New("OpenAI Responses request invariants were not preserved")
	}
	for field := range d.Body() {
		switch strings.ToLower(field) {
		case "model", "input", "stream", "store", "reasoning", "text", "max_output_tokens":
			if field != strings.ToLower(field) {
				return errors.New("use the canonical Responses request field names")
			}
		}
	}
	for _, field := range []string{"messages", "stream_options", "max_tokens", "max_completion_tokens",
		"reasoning_effort", "response_format", "instructions", "background", "completion_window", "conversation", "previous_response_id"} {
		if hasKeyFold(d.Body(), field) {
			return &core.AIRequestFeatureError{ClientType: "openaiwire.Codec", Feature: "responses." + field}
		}
	}
	if value, present := d.Get("/max_output_tokens"); present {
		if err := validatePositiveInteger("/max_output_tokens", value); err != nil {
			return err
		}
	}
	if value, present := d.Get("/reasoning"); present {
		if d.reasoningStyle == ReasoningEffortOmitted {
			return errors.New("reasoning is incompatible with the Responses wire profile")
		}
		object, ok := stringMap(value)
		if !ok || object == nil {
			return errors.New("OpenAI Responses reasoning must be an object")
		}
		for name := range object {
			if strings.EqualFold(name, "effort") && name != "effort" {
				return errors.New("use the canonical Responses reasoning effort field")
			}
		}
	}
	if d.sampling == SamplingReasoningRestricted && profileReasoningEffort(d.Body(), d.reasoningStyle) != "none" {
		if _, present := d.Get("/temperature"); present {
			return &core.AIRequestFeatureError{ClientType: "openaiwire.Codec", Feature: "generation.temperature"}
		}
	}
	return nil
}

type responsesEnvelope struct {
	Model       string          `json:"model"`
	Status      string          `json:"status"`
	ServiceTier string          `json:"service_tier"`
	Error       *responsesError `json:"error"`
	Incomplete  struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
	Output []responsesOutputItem `json:"output"`
	Usage  struct {
		InputTokens         int                    `json:"input_tokens"`
		OutputTokens        int                    `json:"output_tokens"`
		TotalTokens         int                    `json:"total_tokens"`
		InputTokensDetails  promptTokenDetails     `json:"input_tokens_details"`
		OutputTokensDetails completionTokenDetails `json:"output_tokens_details"`
	} `json:"usage"`
}

type responsesOutputItem struct {
	ID      string                 `json:"id"`
	Type    string                 `json:"type"`
	Phase   string                 `json:"phase"`
	Summary []responsesSummaryPart `json:"summary"`
	Content []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

type responsesSummaryPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Output and summary indices identify a part across delta, done and snapshot
// events. Hold later parts while an earlier part can still gain a suffix.
type summaryPartState struct {
	text strings.Builder
	sent int
	done bool
}

type summaryItemState struct {
	parts map[int]*summaryPartState
	next  int
	done  bool
}

type responsesSummaryStream struct {
	items map[int]*summaryItemState
	order []int
	next  int
}

func (s *responsesSummaryStream) item(index int) *summaryItemState {
	item := s.items[index]
	if item == nil {
		item = &summaryItemState{parts: make(map[int]*summaryPartState)}
		s.items[index] = item
		s.order = append(s.order, index)
	}
	return item
}

func (item *summaryItemState) update(index int, text string, full bool) error {
	part := item.parts[index]
	if part == nil {
		part = &summaryPartState{}
		item.parts[index] = part
	}
	if full {
		before := part.text.String()
		if text == before {
			part.done = true
			return nil
		}
		if !strings.HasPrefix(text, before[:part.sent]) || part.done {
			return errors.New("OpenAI Responses reasoning summary disagrees with the completed part")
		}
		part.text.Reset()
		part.done = true
	} else if part.done {
		return errors.New("OpenAI Responses reasoning summary delta follows a completed part")
	}
	part.text.WriteString(text)
	return nil
}

func (item *summaryItemState) complete(parts []responsesSummaryPart) error {
	for index, part := range parts {
		if part.Type == "summary_text" {
			if err := item.update(index, part.Text, true); err != nil {
				return err
			}
		}
	}
	item.done = true
	return nil
}

func (s *responsesSummaryStream) ready() string {
	var text strings.Builder
	for s.next < len(s.order) {
		item := s.items[s.order[s.next]]
		for {
			part := item.parts[item.next]
			if part == nil {
				break
			}
			text.WriteString(part.text.String()[part.sent:])
			part.sent = part.text.Len()
			if !part.done && !item.done {
				return text.String()
			}
			item.next++
		}
		if !item.done {
			break
		}
		s.next++
	}
	return text.String()
}

func (s *responsesSummaryStream) terminalSuffix(output []responsesOutputItem, full, delivered string) (string, error) {
	if output == nil {
		// Compatible endpoints may omit output from their terminal event.
		for _, item := range s.items {
			item.done = true
		}
		return s.ready(), nil
	}
	for index, item := range output {
		state := s.items[index]
		if state == nil || item.Type != "reasoning" {
			continue
		}
		for partIndex, part := range item.Summary {
			prior := state.parts[partIndex]
			if prior != nil && !strings.HasPrefix(part.Text, prior.text.String()[:prior.sent]) {
				return "", errors.New("OpenAI Responses terminal summary part disagrees with delivered text")
			}
		}
	}
	suffix, consistent := strings.CutPrefix(full, delivered)
	if !consistent {
		return "", errors.New("OpenAI Responses terminal output disagrees with delivered reasoning summary")
	}
	return suffix, nil
}

func (item responsesOutputItem) answerText() string {
	if item.Type != "message" || item.Phase == "commentary" {
		return ""
	}
	var answer strings.Builder
	for _, part := range item.Content {
		switch part.Type {
		case "output_text":
			answer.WriteString(part.Text)
		case "refusal":
			answer.WriteString(part.Refusal)
		}
	}
	return answer.String()
}

type responsesError struct {
	Code string `json:"code"`
}

func responsesEndpointError(wire *responsesError) *EndpointError {
	if wire == nil {
		return &EndpointError{Type: "unmapped"}
	}
	code := normalizeWireErrorType(wire.Code)
	switch code {
	case "rate_limit_exceeded", "insufficient_quota":
		return &EndpointError{Code: 429, Type: code}
	case "server_error":
		return &EndpointError{Code: 500, Type: code}
	case "invalid_request_error", "invalid_prompt":
		return &EndpointError{Code: 400, Type: code}
	default:
		return &EndpointError{Type: code}
	}
}

func (r *responsesEnvelope) outputText(stream *responsesTextStream) (string, string) {
	var answer, reasoning strings.Builder
	for index, item := range r.Output {
		switch item.Type {
		case "message":
			if stream != nil && item.Phase == "" {
				if prior := stream.lookup(item.ID, &index); prior != nil {
					item.Phase = prior.phase
				}
			}
			answer.WriteString(item.answerText())
		case "reasoning":
			for _, part := range item.Summary {
				if part.Type == "summary_text" {
					reasoning.WriteString(part.Text)
				}
			}
		}
	}
	if stream != nil && r.Output == nil {
		// Some compatible endpoints omit output from their terminal event.
		for _, item := range stream.items {
			if item.phase != "commentary" {
				answer.WriteString(item.text.String())
			}
		}
	}
	return answer.String(), reasoning.String()
}

type responsesTextItem struct {
	text  strings.Builder
	phase string
	sent  int
	done  bool
}

// Keep message order while the provider is still classifying earlier messages.
// An unclassified item can become commentary even after output_item.done.
type responsesTextStream struct {
	items   []*responsesTextItem
	byID    map[string]*responsesTextItem
	byIndex map[int]*responsesTextItem
	next    int
}

func (s *responsesTextStream) lookup(id string, index *int) *responsesTextItem {
	if item := s.byID[id]; id != "" && item != nil {
		return item
	}
	if index == nil {
		return s.byID[id]
	}
	return s.byIndex[*index]
}

func (s *responsesTextStream) item(id string, index *int) *responsesTextItem {
	item := s.lookup(id, index)
	if item == nil {
		item = &responsesTextItem{}
		s.items = append(s.items, item)
	}
	if id != "" || index == nil {
		s.byID[id] = item
	}
	if index != nil {
		s.byIndex[*index] = item
	}
	return item
}

func (item *responsesTextItem) update(wire *responsesOutputItem, done bool) error {
	if wire.Phase != "" {
		item.phase = wire.Phase
	}
	if done && wire.Content != nil {
		full := wire.answerText()
		if !strings.HasPrefix(full, item.text.String()[:item.sent]) {
			return errors.New("OpenAI Responses output item disagrees with delivered text")
		}
		item.text.Reset()
		item.text.WriteString(full)
	}
	item.done = done
	return nil
}

func (s *responsesTextStream) ready() string {
	var ready strings.Builder
	for s.next < len(s.items) {
		item := s.items[s.next]
		if item.phase != "commentary" {
			if item.phase != "final_answer" {
				break
			}
			ready.WriteString(item.text.String()[item.sent:])
			item.sent = item.text.Len()
			if !item.done {
				break
			}
		}
		s.next++
	}
	return ready.String()
}

func (r *responsesEnvelope) result(answer, reasoning string, source core.AIContentSource) *core.AIResult {
	result := resultFor(answer, r.Model, usage{
		PromptTokens: r.Usage.InputTokens, CompletionTokens: r.Usage.OutputTokens, TotalTokens: r.Usage.TotalTokens,
		PromptTokensDetails: r.Usage.InputTokensDetails, CompletionTokensDetails: r.Usage.OutputTokensDetails,
	})
	result.Response.ServiceTier = openaimodel.ServiceTier(r.ServiceTier)
	result.Response.ContentSource = source
	result.Response.ReasoningContent = reasoning
	return result
}

func (r *responsesEnvelope) finish(result *core.AIResult) (*core.AIResult, error) {
	if r.Error != nil || r.Status == "failed" {
		result.Response.FinishReason = "failed"
		return result, responsesEndpointError(r.Error)
	}
	switch r.Status {
	case "completed":
		result.Response.FinishReason = r.Status
		return result, nil
	case "incomplete":
		result.Response.FinishReason = r.Incomplete.Reason
		if result.Response.FinishReason == "" {
			result.Response.FinishReason = r.Status
		}
		return result, nil
	default:
		return result, errors.New("OpenAI Responses returned without a completed or incomplete status")
	}
}

func (c *codec) decodeResponses(body io.Reader) (*core.AIResult, error) {
	var response responsesEnvelope
	reader := &responseDecodeReader{reader: body}
	if err := json.NewDecoder(reader).Decode(&response); err != nil {
		if reader.readError != nil && !errors.Is(err, reader.readError) {
			err = errors.Join(err, reader.readError)
		}
		return nil, &responseDecodeError{cause: err, readError: reader.readError}
	}
	answer, reasoning := response.outputText(nil)
	source := core.AIContentSourceFinal
	if c.reasoningContentFallback && answer == "" && reasoning != "" {
		answer, source = reasoning, core.AIContentSourceReasoningFallback
	}
	return response.finish(response.result(answer, reasoning, source))
}

func (c *codec) decodeResponsesStream(body io.Reader, callback core.StreamCallback) (*core.AIResult, error) {
	parser := newSSEParser(body, c.maxSSEEventBytes)
	var answer, reasoning strings.Builder
	var snapshot responsesEnvelope
	chunks := 0
	output := responsesTextStream{byID: make(map[string]*responsesTextItem), byIndex: make(map[int]*responsesTextItem)}
	summaries := responsesSummaryStream{items: make(map[int]*summaryItemState)}
	var deliveredText strings.Builder
	current := func() *core.AIResult {
		source := core.AIContentSourceFinal
		if c.reasoningContentFallback && reasoning.Len() != 0 {
			source = core.AIContentSourceReasoningFallback
			if deliveredText.Len() > 0 {
				source = core.AIContentSourceMixed
			}
		}
		return snapshot.result(answer.String(), reasoning.String(), source)
	}
	emit := func(content, summary string) error {
		if content == "" && summary == "" {
			return nil
		}
		chunk := core.StreamChunk{Content: content, ReasoningContent: summary, ContentSource: core.AIContentSourceFinal,
			Delta: true, Index: chunks, Model: snapshot.Model}
		if content != "" {
			deliveredText.WriteString(content)
		} else if c.reasoningContentFallback {
			chunk.Content, chunk.ContentSource = summary, core.AIContentSourceReasoningFallback
		}
		answer.WriteString(chunk.Content)
		reasoning.WriteString(summary)
		chunks++
		return callback(chunk)
	}
	partial := func(err error) (*core.AIResult, error) {
		return streamDecodeFailure(current(), chunks > 0, err)
	}
	for {
		event, err := parser.Next()
		if errors.Is(err, io.EOF) || event.Done {
			return partial(errors.New("OpenAI Responses stream ended before a terminal event"))
		}
		if err != nil {
			return partial(err)
		}
		var message struct {
			Type         string               `json:"type"`
			Delta        string               `json:"delta"`
			Code         string               `json:"code"`
			ItemID       string               `json:"item_id"`
			OutputIndex  *int                 `json:"output_index"`
			SummaryIndex int                  `json:"summary_index"`
			Text         string               `json:"text"`
			Part         responsesSummaryPart `json:"part"`
			Item         *responsesOutputItem `json:"item"`
			Response     *responsesEnvelope   `json:"response"`
		}
		if json.Unmarshal(event.Data, &message) != nil {
			return partial(errors.New("decode OpenAI Responses stream event"))
		}
		if message.Response != nil {
			snapshot = *message.Response
		}
		outputIndex := 0
		if message.OutputIndex != nil {
			outputIndex = *message.OutputIndex
		}
		switch message.Type {
		case "response.output_item.added", "response.output_item.done":
			if item := message.Item; item != nil && item.Type == "reasoning" {
				state := summaries.item(outputIndex)
				if message.Type == "response.output_item.done" {
					if err := state.complete(item.Summary); err != nil {
						return partial(err)
					}
					if emit("", summaries.ready()) != nil {
						return current(), nil
					}
				}
			}
			if item := message.Item; item != nil && item.Type == "message" {
				state := output.item(item.ID, message.OutputIndex)
				if err := state.update(item, message.Type == "response.output_item.done"); err != nil {
					return partial(err)
				}
				if emit(output.ready(), "") != nil {
					return current(), nil
				}
			}
		case "response.output_text.delta", "response.refusal.delta":
			item := output.item(message.ItemID, message.OutputIndex)
			if item.phase != "commentary" {
				item.text.WriteString(message.Delta)
			}
			if emit(output.ready(), "") != nil {
				return current(), nil
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_summary_text.done", "response.reasoning_summary_part.done":
			value := message.Delta
			switch message.Type {
			case "response.reasoning_summary_text.done":
				value = message.Text
			case "response.reasoning_summary_part.done":
				if message.Part.Type != "summary_text" {
					continue
				}
				value = message.Part.Text
			}
			if err := summaries.item(outputIndex).update(message.SummaryIndex, value, message.Type != "response.reasoning_summary_text.delta"); err != nil {
				return partial(err)
			}
			if emit("", summaries.ready()) != nil {
				return current(), nil
			}
		case "error":
			return partial(responsesEndpointError(&responsesError{Code: message.Code}))
		case "response.failed", "response.completed", "response.incomplete":
			if message.Response == nil || message.Type != "response."+snapshot.Status {
				return partial(errors.New("OpenAI Responses stream terminal event has no matching response status"))
			}
			// A terminal snapshot may contain an item or channel that had no visible deltas.
			final, summary := snapshot.outputText(&output)
			remaining, consistent := strings.CutPrefix(final, deliveredText.String())
			if !consistent {
				return partial(errors.New("OpenAI Responses terminal output disagrees with delivered text"))
			}
			summary, err = summaries.terminalSuffix(snapshot.Output, summary, reasoning.String())
			if err != nil {
				return partial(err)
			}
			if emit("", summary) != nil {
				return current(), nil
			}
			if emit(remaining, "") != nil {
				return current(), nil
			}
			result, err := snapshot.finish(current())
			if err != nil {
				return streamDecodeFailure(result, chunks > 0, err)
			}
			_ = callback(core.StreamChunk{Index: chunks, FinishReason: result.Response.FinishReason,
				Model: result.Response.Model, Usage: &result.Response.Usage, ContentSource: result.Response.ContentSource})
			return result, nil
		}
	}
}
