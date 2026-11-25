package dto

import "github.com/QuantumNous/new-api/constant"

// 这里不好动就不动了，本来想独立出来的（
type OpenAIModels struct {
	Id                     string                  `json:"id"`
	Object                 string                  `json:"object"`
	Created                int                     `json:"created"`
	OwnedBy                string                  `json:"owned_by"`
	SupportedEndpointTypes []constant.EndpointType `json:"supported_endpoint_types"`
}

type AnthropicModel struct {
	ID          string `json:"id"`
	CreatedAt   string `json:"created_at"`
	DisplayName string `json:"display_name"`
	Type        string `json:"type"`
}

type GeminiModel struct {
	Name                       interface{}   `json:"name"`
	BaseModelId                interface{}   `json:"baseModelId,omitempty"`
	Version                    interface{}   `json:"version,omitempty"`
	DisplayName                interface{}   `json:"displayName,omitempty"`
	Description                interface{}   `json:"description,omitempty"`
	InputTokenLimit            interface{}   `json:"inputTokenLimit,omitempty"`
	OutputTokenLimit           interface{}   `json:"outputTokenLimit,omitempty"`
	SupportedGenerationMethods []interface{} `json:"supportedGenerationMethods,omitempty"`
	Thinking                   interface{}   `json:"thinking,omitempty"`
	Temperature                interface{}   `json:"temperature,omitempty"`
	MaxTemperature             interface{}   `json:"maxTemperature,omitempty"`
	TopP                       interface{}   `json:"topP,omitempty"`
	TopK                       interface{}   `json:"topK,omitempty"`
}
