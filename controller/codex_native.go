package controller

import (
	"net/http"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

func RelayCodexNative(ctx *gin.Context) {
	if service.CodexNativeChannelID() <= 0 {
		RelayNotImplemented(ctx)
		return
	}
	if ctx.ContentType() != "application/json" {
		ctx.JSON(http.StatusUnsupportedMediaType, gin.H{"error": types.OpenAIError{Type: "invalid_request_error", Message: "Codex native requests require JSON"}})
		return
	}
	ctx.Request.Body = http.MaxBytesReader(ctx.Writer, ctx.Request.Body, 128<<10)
	storage, err := common.GetBodyStorage(ctx)
	if err != nil {
		status := http.StatusBadRequest
		if common.IsRequestBodyTooLargeError(err) {
			status = http.StatusRequestEntityTooLarge
		}
		ctx.JSON(status, gin.H{"error": types.OpenAIError{Type: "invalid_request_error", Message: "Cannot read Codex native request (128 KiB maximum)"}})
		return
	}
	body, err := storage.Bytes()
	if err != nil {
		ctx.JSON(http.StatusInternalServerError, gin.H{"error": types.OpenAIError{Type: "new_api_error", Message: "Cannot read Codex request storage"}})
		return
	}
	status, response, relayErr := service.RelayCodexNative(ctx, body)
	if relayErr != nil {
		ctx.JSON(relayErr.StatusCode, gin.H{"error": relayErr.ToOpenAIError()})
		return
	}
	if status == http.StatusAccepted {
		ctx.Status(status)
		return
	}
	ctx.Data(status, "application/json", response)
}
