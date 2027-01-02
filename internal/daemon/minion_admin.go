package daemon

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/aiguy110/tandem/internal/invites"
)

// MinionAdminPath is local owner CLI access, distinct from Iroh redemption.
const MinionAdminPath = "/internal/minions"

func (d *server) openMinionAdmin(inference *peerInference) {
	d.routes.exact(MinionAdminPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		fail := func(status int, err string) {
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err})
		}
		credential, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if caller, ok := d.inferenceKeys.Authenticate(credential); !ok || caller.Kind != "daemon" {
			fail(http.StatusUnauthorized, "unauthorized")
			return
		}
		switch r.Method {
		case http.MethodGet:
			rows, err := d.inviteService.Minions()
			if err != nil {
				fail(http.StatusInternalServerError, err.Error())
				return
			}
			_ = json.NewEncoder(w).Encode(rows)
		case http.MethodPost:
			var req struct {
				Action   string   `json:"action"`
				ID       string   `json:"id"`
				Session  string   `json:"session"`
				Models   []string `json:"models"`
				Lifetime string   `json:"lifetime"`
				Confirm  *bool    `json:"confirm"`
			}
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
				fail(http.StatusBadRequest, "invalid minion request")
				return
			}
			var err error
			switch req.Action {
			case "create":
				var lifetime time.Duration
				if req.Lifetime != "" {
					lifetime, err = time.ParseDuration(req.Lifetime)
					if err != nil || lifetime < invites.MinLifetime || lifetime > invites.MaxLifetime {
						fail(http.StatusBadRequest, "minion lifetime must be 1m to 720h")
						return
					}
				}
				if d.agents.Get(req.Session) == nil {
					fail(http.StatusBadRequest, "choose an open local session")
					return
				}
				if err = inference.minionModels(r.Context(), req.Models); err != nil {
					fail(http.StatusBadRequest, err.Error())
					return
				}
				confirm := req.Confirm == nil || *req.Confirm
				phrase, info, err := d.inviteService.CreateMinion(r.Context(), req.Session, req.Models, confirm, lifetime)
				if err != nil {
					fail(http.StatusBadRequest, err.Error())
					return
				}
				_ = json.NewEncoder(w).Encode(struct {
					Phrase string `json:"phrase"`
					invites.MinionInfo
				}{phrase, info})
				return
			case "approve":
				err = d.inviteService.ApproveMinion(req.ID)
			case "dismiss":
				err = d.inviteService.DismissMinion(req.ID)
			default:
				fail(http.StatusBadRequest, "unknown minion action")
				return
			}
			if err != nil {
				fail(http.StatusBadRequest, err.Error())
				return
			}
			_ = json.NewEncoder(w).Encode(struct{}{})
		default:
			w.Header().Set("Allow", "GET, POST")
			fail(http.StatusMethodNotAllowed, "method not allowed")
		}
	})
}
