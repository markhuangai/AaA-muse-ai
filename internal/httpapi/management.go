package httpapi

import (
	"log/slog"
	"net/http"
	"strings"

	"github.com/markhuangai/AaA-muse-ai/internal/inference"
	"github.com/markhuangai/AaA-muse-ai/internal/worker"
)

const managementPrefix = workerPrefix + "management/v1/"
const managementCheck = managementPrefix + "check"
const managementPickup = managementPrefix + "pickup"

func (h *Handler) workerManagement(w *response, r *http.Request, logger *slog.Logger, route string, body []byte) {
	if h.Broker == nil {
		inferenceError(w, inference.Reject("broker_unavailable", 503))
		return
	}
	credential := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	var result any
	var err error
	if route == managementCheck {
		var input worker.ManagementCheck
		if err = decodeInferenceInput(body, &input, "protocol_version", "sequence", "invocation_id", "agent_tasks"); err == nil {
			var reply worker.ManagementReply
			reply, err = h.Broker.CheckManagement(r.Context(), logger, credential, input)
			w.workerID = reply.WorkerID
			result = reply
		}
	} else {
		var input worker.TaskPickup
		if err = decodeInferenceInput(body, &input, "protocol_version", "submission_id", "task_id", "invocation_id"); err == nil {
			w.controlOperation = input.Task
			result, w.workerID, err = h.Broker.PickupManagementTask(r.Context(), logger, credential, input)
		}
	}
	if err != nil {
		workerControlError(w, logger, "management", err)
		return
	}
	writeJSON(w, 200, result)
}
