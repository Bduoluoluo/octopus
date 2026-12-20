package openaichat

import (
	"encoding/json"

	"github.com/xuanli27/octopus/internal/protocol/shared"
	"github.com/xuanli27/octopus/internal/transformer/model"
)

func (value OpenAIError) MarshalJSON() ([]byte, error) { return json.Marshal(value.Detail) }

func (value *OpenAIError) UnmarshalJSON(data []byte) error {
	return json.Unmarshal(data, &value.Detail)
}

func (value *Choice) UnmarshalJSON(data []byte) error {
	type plain Choice
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Choice(decoded)
	value.Fields = fields
	return nil
}

func (value Choice) MarshalJSON() ([]byte, error) {
	type plain Choice
	return encodeFields(plain(value), value.Fields)
}

func decodeFields(data []byte, target any) (model.ProtocolFields, error) {
	if err := json.Unmarshal(data, target); err != nil {
		return nil, err
	}
	var fields model.ProtocolFields
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	return extraFields(target, fields), nil
}

func extraFields(target any, fields model.ProtocolFields) model.ProtocolFields {
	known := shared.JSONFieldNames(target)
	for name, raw := range fields {
		if known[name] && !shared.IsNull(raw) {
			delete(fields, name)
		}
	}
	return fields
}

func encodeFields(value any, extra model.ProtocolFields) ([]byte, error) {
	data, err := json.Marshal(value)
	if err != nil || len(extra) == 0 {
		return data, err
	}
	var fields model.ProtocolFields
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	for key, raw := range extra {
		if _, exists := fields[key]; !exists {
			fields[key] = raw
		}
	}
	return json.Marshal(fields)
}

func chatExtensions(fields model.ProtocolFields) *model.ProviderExtensions {
	if len(fields) == 0 {
		return nil
	}
	return &model.ProviderExtensions{OpenAIChat: &model.ProtocolExtension{Fields: fields}}
}

func chatFields(extension *model.ProviderExtensions) model.ProtocolFields {
	if extension == nil || extension.OpenAIChat == nil {
		return nil
	}
	return extension.OpenAIChat.Fields
}

func (value *Request) UnmarshalJSON(data []byte) error {
	type plain Request
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Request(decoded)
	value.Fields = fields
	if value.ToolChoice != nil && value.ToolChoice.NamedToolChoice != nil {
		choiceType := value.ToolChoice.NamedToolChoice.Type
		if choiceType != "function" && choiceType != "allowed_tools" {
			var raw model.ProtocolFields
			if err := json.Unmarshal(data, &raw); err != nil {
				return err
			}
			value.Fields["tool_choice"] = raw["tool_choice"]
		}
	}
	return nil
}

func (value Request) MarshalJSON() ([]byte, error) {
	type plain Request
	return encodeFields(plain(value), value.Fields)
}

func (value *Message) UnmarshalJSON(data []byte) error {
	type plain Message
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Message(decoded)
	value.Fields = fields
	return nil
}

func (value Message) MarshalJSON() ([]byte, error) {
	type plain Message
	return encodeFields(plain(value), value.Fields)
}

func (value *Annotation) UnmarshalJSON(data []byte) error {
	type plain Annotation
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Annotation(decoded)
	value.Fields = fields
	return nil
}

func (value Annotation) MarshalJSON() ([]byte, error) {
	type plain Annotation
	return encodeFields(plain(value), value.Fields)
}

func (value *URLCitation) UnmarshalJSON(data []byte) error {
	type plain URLCitation
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = URLCitation(decoded)
	value.Fields = fields
	return nil
}

func (value URLCitation) MarshalJSON() ([]byte, error) {
	type plain URLCitation
	return encodeFields(plain(value), value.Fields)
}

func (value *MessageContentPart) UnmarshalJSON(data []byte) error {
	type plain MessageContentPart
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = MessageContentPart(decoded)
	value.Fields = fields
	return nil
}

func (value MessageContentPart) MarshalJSON() ([]byte, error) {
	type plain MessageContentPart
	return encodeFields(plain(value), value.Fields)
}

func (value *Response) UnmarshalJSON(data []byte) error {
	type plain Response
	var decoded plain
	var envelope model.ProtocolFields
	if err := json.Unmarshal(data, &envelope); err != nil {
		return err
	}
	var preservedError json.RawMessage
	if raw, exists := envelope["error"]; exists && emptyError(raw) {
		preservedError = raw
		delete(envelope, "error")
		var err error
		data, err = json.Marshal(envelope)
		if err != nil {
			return err
		}
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	*value = Response(decoded)
	value.Fields = extraFields(&decoded, envelope)
	if len(preservedError) > 0 {
		value.Fields["error"] = preservedError
	}
	return nil
}

func (value Response) MarshalJSON() ([]byte, error) {
	type plain Response
	return encodeFields(plain(value), value.Fields)
}

func (value *Tool) UnmarshalJSON(data []byte) error {
	type plain Tool
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Tool(decoded)
	value.Fields = fields
	return nil
}

func (value Tool) MarshalJSON() ([]byte, error) {
	type plain Tool
	return encodeFields(plain(value), value.Fields)
}

func (value *Function) UnmarshalJSON(data []byte) error {
	type plain Function
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = Function(decoded)
	value.Fields = fields
	return nil
}

func (value Function) MarshalJSON() ([]byte, error) {
	type plain Function
	return encodeFields(plain(value), value.Fields)
}

func (value *FunctionCall) UnmarshalJSON(data []byte) error {
	type plain FunctionCall
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = FunctionCall(decoded)
	value.Fields = fields
	return nil
}

func (value FunctionCall) MarshalJSON() ([]byte, error) {
	type plain FunctionCall
	return encodeFields(plain(value), value.Fields)
}

func (value *ToolCall) UnmarshalJSON(data []byte) error {
	type plain ToolCall
	var decoded plain
	fields, err := decodeFields(data, &decoded)
	if err != nil {
		return err
	}
	*value = ToolCall(decoded)
	value.Fields = fields
	return nil
}

func (value ToolCall) MarshalJSON() ([]byte, error) {
	type plain ToolCall
	return encodeFields(plain(value), value.Fields)
}
