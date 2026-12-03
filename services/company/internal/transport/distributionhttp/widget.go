package distributionhttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path"

	"github.com/google/uuid"
	"github.com/sk1fy/team-os-backend/services/company/internal/application"
)

type WidgetRuntimeService interface {
	DistributionWidgetRuntime(context.Context, application.DistributionWidgetRuntimeInput) (json.RawMessage, error)
}

func (h *Handler) widgetRuntime(w http.ResponseWriter, r *http.Request, d *json.Decoder, company, installation uuid.UUID) {
	var in application.DistributionWidgetRuntimeInput
	var extra any
	if d.Decode(&in) != nil || !errors.Is(d.Decode(&extra), io.EOF) {
		widgetError(w, 400, "Некорректные параметры")
		return
	}
	if in.CompanyID != company || in.InstallationID != installation {
		widgetError(w, 403, "Подключение не совпадает")
		return
	}
	service, ok := h.Service.(WidgetRuntimeService)
	if !ok {
		widgetError(w, 503, "Сервис недоступен")
		return
	}
	raw, e := service.DistributionWidgetRuntime(r.Context(), in)
	if e != nil {
		widgetServiceError(w, e)
		return
	}
	var state struct {
		State string `json:"state"`
	}
	_ = json.Unmarshal(raw, &state)
	if state.State == "outcome_unknown" {
		w.WriteHeader(202)
	}
	_, _ = w.Write(raw)
}

func widgetError(w http.ResponseWriter, status int, message string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "status": status}})
}

func widgetServiceError(w http.ResponseWriter, e error) {
	status := 503
	message := "Источник данных недоступен"
	var app *application.Error
	if errors.As(e, &app) {
		message = app.Message
		switch app.Kind {
		case application.ErrorValidation:
			status = 400
		case application.ErrorForbidden:
			status = 403
		case application.ErrorNotFound:
			status = 404
		case application.ErrorConflict:
			status = 409
		}
	}
	widgetError(w, status, message)
}

type ProductWidgetService interface {
	WidgetSchedule(context.Context, string, application.WidgetScheduleInput) (json.RawMessage, error)
	DistributionWidgetSetup(context.Context, application.WidgetSetupInput) (json.RawMessage, error)
}

func (h *Handler) productWidget(w http.ResponseWriter, r *http.Request, d *json.Decoder, company, installation uuid.UUID, capability string) {
	svc, ok := h.Service.(ProductWidgetService)
	if !ok {
		widgetError(w, 503, "Сервис недоступен")
		return
	}
	decode := func(in any) bool {
		var extra any
		if d.Decode(in) != nil || !errors.Is(d.Decode(&extra), io.EOF) {
			widgetError(w, 400, "Некорректные параметры")
			return false
		}
		return true
	}
	scopeMatches := func(c, i uuid.UUID) bool {
		if c != company || i != installation {
			widgetError(w, 403, "Подключение не совпадает")
			return false
		}
		return true
	}
	var raw json.RawMessage
	var err error
	if capability == "widget-setup" {
		var in application.WidgetSetupInput
		if !decode(&in) || !scopeMatches(in.CompanyID, in.InstallationID) {
			return
		}
		raw, err = svc.DistributionWidgetSetup(r.Context(), in)
	} else {
		var in application.WidgetScheduleInput
		if !decode(&in) || !scopeMatches(in.CompanyID, in.InstallationID) {
			return
		}
		in.SigningKeyID = r.Header.Get("X-Distribution-Key-Id")
		raw, err = svc.WidgetSchedule(r.Context(), path.Base(r.URL.Path), in)
	}
	if err != nil {
		widgetServiceError(w, err)
		return
	}
	_, _ = w.Write(raw)
}
