package model

import (
	"reflect"
	"strings"
)

// StreamAggregator keeps the latest response metadata and the content needed to
// reconstruct each choice. Only the last transport metadata survives.
type StreamAggregator struct {
	response  *InternalLLMResponse
	choices   map[int]*aggregatedChoice
	events    []StreamEvent
	fragments *streamFragments
}

type aggregatedChoice struct {
	choice                              Choice
	text, reasoning, signature, refusal strings.Builder
	audio, transcript                   strings.Builder
	arguments                           map[int]*strings.Builder
	reconstructReasoning                bool
}

func (result *InternalLLMResponse) mergeStreamMetadata(chunk *InternalLLMResponse) {
	if chunk.ID != "" {
		result.ID = chunk.ID
	}
	if chunk.Model != "" {
		result.Model = chunk.Model
	}
	if chunk.Created != 0 {
		result.Created = chunk.Created
	}
	if chunk.SystemFingerprint != "" {
		result.SystemFingerprint = chunk.SystemFingerprint
	}
	if chunk.ServiceTier != "" {
		result.ServiceTier = chunk.ServiceTier
	}
	if chunk.Status != "" {
		result.Status = chunk.Status
	}
	if chunk.IncompleteDetails != nil {
		result.IncompleteDetails = cloneRawMessage(chunk.IncompleteDetails)
	}
	if chunk.ProviderExtensions != nil {
		result.ProviderExtensions = mergeStreamExtensions(result.ProviderExtensions, chunk.ProviderExtensions)
	}
	if chunk.Usage != nil {
		result.Usage = chunk.Usage
	}
	if len(chunk.RawResponsesOutputItems) > 0 {
		result.RawResponsesOutputItems = cloneRawMessage(chunk.RawResponsesOutputItems)
	}
	if chunk.Error != nil {
		result.Error = chunk.Error
	}
}

// AddEvents avoids building a second copy of each text delta. The indexed
// blocks already reconstruct the final text, including late citations.
func (a *StreamAggregator) AddEvents(events []StreamEvent) {
	if len(events) == 1 {
		event := &events[0]
		if event.Kind == StreamEventKindTextDelta && event.NativeItem == nil && event.Delta != nil && event.Delta.Refusal == "" {
			chunk := event.responseMetadata()
			chunk.Choices = []Choice{{Index: event.Index}}
			chunk.ProtocolEvents = events
			a.Add(&chunk)
			return
		}
	}
	a.Add(InternalResponseFromStreamEvents(events))
}

func (a *StreamAggregator) Add(chunk *InternalLLMResponse) {
	if chunk == nil || chunk.Object == "[DONE]" {
		return
	}
	if a.response == nil {
		a.response = &InternalLLMResponse{Object: "chat.completion"}
		a.choices = make(map[int]*aggregatedChoice)
	}
	a.response.mergeStreamMetadata(chunk)
	for _, choice := range chunk.Choices {
		current := a.choices[choice.Index]
		if current == nil {
			current = &aggregatedChoice{choice: Choice{Index: choice.Index, Message: &Message{}}}
			a.choices[choice.Index] = current
		}
		current.merge(choice)
	}
	events := chunk.ProtocolEvents
	if len(events) == 0 {
		events = StreamEventsFromInternalResponse(chunk)
	}
	for _, event := range events {
		a.recordBlockEvent(event)
	}
}

func (a *StreamAggregator) Reset() {
	*a = StreamAggregator{}
}

func (a *StreamAggregator) Response() *InternalLLMResponse {
	return a.build(false)
}

func (a *StreamAggregator) BuildAndReset() *InternalLLMResponse {
	response := a.build(true)
	a.Reset()
	return response
}

func (a *StreamAggregator) build(consume bool) *InternalLLMResponse {
	if a == nil || a.response == nil {
		return nil
	}
	result := *a.response
	result.Choices = make([]Choice, 0, len(a.choices))
	for _, current := range a.choices {
		result.Choices = append(result.Choices, current.choice)
	}
	// A snapshot may be read or changed while the stream continues. Only the
	// final drain can transfer ownership directly to the caller.
	if !consume {
		result = cloneProtocolValue(reflect.ValueOf(result)).Interface().(InternalLLMResponse)
	}
	if err := applyCitationBlocks(&result, a.events); err != nil && result.Error == nil {
		result.Error = &ResponseError{StatusCode: 502, Detail: ErrorDetail{Type: "protocol_aggregation_error", Message: err.Error()}}
	}
	for _, event := range a.events {
		if event.Kind != StreamEventKindMessageStop || event.Message == nil || event.ProviderExtensions == nil || event.ProviderExtensions.OpenAI == nil || len(event.ProviderExtensions.OpenAI.RawResponseItems) == 0 {
			continue
		}
		for index := range result.Choices {
			if result.Choices[index].Index == event.Index {
				cloned := CloneRequest(&InternalLLMRequest{Messages: []Message{*event.Message}})
				result.Choices[index].Message = &cloned.Messages[0]
			}
		}
	}
	return &result
}

// Adjacent deltas can share one block record without changing the frames sent
// to clients. Keep explicit block boundaries and late item IDs for citations.
type streamFragments struct {
	text, refusal, thinking, signature, arguments strings.Builder
}

func (a *StreamAggregator) recordBlockEvent(event StreamEvent) {
	if event.Kind != StreamEventKindMessageStop {
		event.ProviderExtensions = nil
		event.Message = nil
	}
	if event.Kind == StreamEventKindThinkingDelta || event.Kind == StreamEventKindSignatureDelta {
		// applyCitationBlocks rebuilds these from the indexed events.
		if current := a.choices[event.Index]; current != nil && event.NativeItem == nil {
			current.reconstructReasoning = true
			current.choice.Message.ReasoningBlocks = nil
		}
	}
	if event.NativeItem != nil || event.Kind == StreamEventKindContentBlockStop || event.Kind == StreamEventKindToolCallStop || event.Kind == StreamEventKindMessageStop {
		a.fragments = nil
		a.events = append(a.events, event)
		return
	}
	if streamBlockKind(event) == "" {
		if event.OutputIndex != nil && event.ItemID != "" {
			a.events = append(a.events, event)
			a.fragments = nil
		}
		return
	}
	if event.Delta != nil && len(a.events) > 0 {
		last := &a.events[len(a.events)-1]
		if canJoinDeltas(last, &event) {
			if a.fragments == nil {
				a.fragments = &streamFragments{}
				delta := *last.Delta
				last.Delta = &delta
			}
			f := a.fragments
			d := last.Delta
			d.Text = appendFragment(&f.text, d.Text, event.Delta.Text)
			d.Refusal = appendFragment(&f.refusal, d.Refusal, event.Delta.Refusal)
			d.Thinking = appendFragment(&f.thinking, d.Thinking, event.Delta.Thinking)
			d.Signature = appendFragment(&f.signature, d.Signature, event.Delta.Signature)
			d.Arguments = appendFragment(&f.arguments, d.Arguments, event.Delta.Arguments)
			return
		}
	}
	a.fragments = nil
	a.events = append(a.events, event)
}

func canJoinDeltas(previous, next *StreamEvent) bool {
	if previous.Kind != next.Kind || previous.NativeItem != nil || previous.Delta == nil || previous.Index != next.Index || previous.ItemID != next.ItemID {
		return false
	}
	sameIndex := func(x, y *int) bool { return x == y || x != nil && y != nil && *x == *y }
	if !sameIndex(previous.OutputIndex, next.OutputIndex) || !sameIndex(previous.ContentIndex, next.ContentIndex) {
		return false
	}
	switch next.Kind {
	case StreamEventKindTextDelta, StreamEventKindThinkingDelta, StreamEventKindSignatureDelta:
		return true
	case StreamEventKindToolCallDelta:
		return previous.ToolCall != nil && next.ToolCall != nil &&
			previous.ToolCall.Index == next.ToolCall.Index && previous.ToolCall.Type == next.ToolCall.Type &&
			previous.Delta.Arguments != "" && next.Delta.Arguments != ""
	}
	return false
}

func appendFragment(buffer *strings.Builder, current, fragment string) string {
	if fragment == "" {
		return current
	}
	if buffer.Len() == 0 {
		if current == "" {
			return fragment
		}
		buffer.WriteString(current)
	}
	buffer.WriteString(fragment)
	return buffer.String()
}

func (current *aggregatedChoice) merge(choice Choice) {
	existingChoice := &current.choice
	message := existingChoice.Message
	if choice.ProviderExtensions != nil {
		existingChoice.ProviderExtensions = mergeStreamExtensions(existingChoice.ProviderExtensions, choice.ProviderExtensions)
	}
	if choice.Delta != nil {
		delta := choice.Delta
		message.Annotations = append(message.Annotations, delta.Annotations...)
		if delta.ProviderExtensions != nil {
			message.ProviderExtensions = mergeStreamExtensions(message.ProviderExtensions, delta.ProviderExtensions)
		}
		if delta.Role != "" {
			message.Role = delta.Role
		}
		if delta.Content.Content != nil {
			if message.Content.Content == nil {
				message.Content.Content = new(string)
			}
			*message.Content.Content = appendFragment(&current.text, *message.Content.Content, *delta.Content.Content)
		}
		if len(delta.Content.MultipleContent) > 0 {
			message.Content.MultipleContent = append(message.Content.MultipleContent, delta.Content.MultipleContent...)
		}
		if len(delta.Images) > 0 {
			message.Content.MultipleContent = append(message.Content.MultipleContent, delta.Images...)
		}
		if delta.Audio != nil {
			if message.Audio == nil {
				message.Audio = &OutputAudio{}
			}
			if delta.Audio.ID != "" {
				message.Audio.ID = delta.Audio.ID
			}
			if delta.Audio.ExpiresAt > 0 {
				message.Audio.ExpiresAt = delta.Audio.ExpiresAt
			}
			message.Audio.Data = appendFragment(&current.audio, message.Audio.Data, delta.Audio.Data)
			message.Audio.Transcript = appendFragment(&current.transcript, message.Audio.Transcript, delta.Audio.Transcript)
		}
		if reasoning := delta.GetReasoningContent(); reasoning != "" {
			if message.ReasoningContent == nil {
				message.ReasoningContent = new(string)
			}
			*message.ReasoningContent = appendFragment(&current.reasoning, *message.ReasoningContent, reasoning)
		}
		for _, toolCall := range delta.ToolCalls {
			var arguments *strings.Builder
			if toolCall.Function.Arguments != "" {
				if current.arguments == nil {
					current.arguments = make(map[int]*strings.Builder)
				}
				arguments = current.arguments[toolCall.Index]
				if arguments == nil {
					arguments = new(strings.Builder)
					current.arguments[toolCall.Index] = arguments
				}
			}
			message.ToolCalls = mergeToolCallDelta(message.ToolCalls, toolCall, arguments)
		}
		if delta.Refusal != "" {
			message.Refusal = appendFragment(&current.refusal, message.Refusal, delta.Refusal)
		}
		if delta.ReasoningSignature != nil {
			if message.ReasoningSignature == nil {
				message.ReasoningSignature = new(string)
			}
			*message.ReasoningSignature = appendFragment(&current.signature, *message.ReasoningSignature, *delta.ReasoningSignature)
		}
		if !current.reconstructReasoning {
			message.ReasoningBlocks = append(message.ReasoningBlocks, delta.ReasoningBlocks...)
		}
		message.RedactedThinkingBlocks = append(message.RedactedThinkingBlocks, delta.RedactedThinkingBlocks...)
	}
	if choice.StopSequence != nil {
		existingChoice.StopSequence = choice.StopSequence
	}
	if choice.FinishReason != nil {
		existingChoice.FinishReason = choice.FinishReason
	}
	if choice.Logprobs != nil {
		if existingChoice.Logprobs == nil {
			existingChoice.Logprobs = &LogprobsContent{}
		}
		existingChoice.Logprobs.Content = append(existingChoice.Logprobs.Content, choice.Logprobs.Content...)
	}
}

func MergeToolCallDelta(toolCalls []ToolCall, delta ToolCall) []ToolCall {
	return mergeToolCallDelta(toolCalls, delta, nil)
}

func mergeToolCallDelta(toolCalls []ToolCall, delta ToolCall, arguments *strings.Builder) []ToolCall {
	for i, tc := range toolCalls {
		if tc.Index == delta.Index {
			if delta.ProviderExtensions != nil {
				toolCalls[i].ProviderExtensions = CloneProviderExtensions(delta.ProviderExtensions)
			}
			if delta.ThoughtSignature != "" {
				toolCalls[i].ThoughtSignature = delta.ThoughtSignature
			}
			if delta.ID != "" {
				toolCalls[i].ID = delta.ID
			}
			if delta.Type != "" {
				toolCalls[i].Type = delta.Type
			}
			if delta.Function.Name != "" {
				if toolCalls[i].Function.Name == "" {
					toolCalls[i].Function.Name = delta.Function.Name
				} else if toolCalls[i].Function.Name != delta.Function.Name {
					toolCalls[i].Function.Name += delta.Function.Name
				}
			}
			if arguments != nil {
				toolCalls[i].Function.Arguments = appendFragment(arguments, tc.Function.Arguments, delta.Function.Arguments)
			} else if delta.Function.Arguments != "" {
				toolCalls[i].Function.Arguments += delta.Function.Arguments
			}
			return toolCalls
		}
	}
	return append(toolCalls, delta)
}
