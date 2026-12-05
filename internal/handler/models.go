package handler

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/copilot"
	"github.com/olohmann/ghcp-sdk-oai-wrapper/internal/oai"
)

type modelLister interface {
	ListModels(context.Context) ([]copilot.Model, error)
}

// Models returns the handler for GET /v1/models.
func Models(client modelLister, logger *slog.Logger) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			oai.WriteError(w, http.StatusMethodNotAllowed, "method not allowed", "invalid_request_error")
			return
		}

		models, err := client.ListModels(r.Context())
		if err != nil {
			logger.Error("failed to list models", "error", err)
			if e, ok := copilot.AsError(err); ok && e.Status == http.StatusUnauthorized {
				oai.WriteError(w, e.Status, e.Message, "authentication_error")
				return
			}
			oai.WriteError(w, http.StatusBadGateway, "failed to list models", "server_error")
			return
		}

		data := make([]oai.ModelObject, 0, len(models))
		for _, m := range models {
			data = append(data, oai.ModelObject{
				ID:                        m.ID,
				Object:                    "model",
				Created:                   oai.NowUnix(),
				OwnedBy:                   "github-copilot",
				Name:                      m.Name,
				ContextWindow:             m.ContextWindow,
				SupportsVision:            m.Vision,
				SupportsReasoningEffort:   len(m.ReasoningEfforts) > 0,
				SupportedReasoningEfforts: m.ReasoningEfforts,
			})
		}

		oai.WriteJSON(w, http.StatusOK, oai.ModelListResponse{
			Object: "list",
			Data:   data,
		})
	}
}
