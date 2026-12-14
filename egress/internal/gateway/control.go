package gateway

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/garamsh/mvmd/lib/egressapi"
)

// maxTable bounds the body of a table the control API reads.
const maxTable = 16 << 20

// ControlHandler serves the control API (lib/egressapi): PUT of the whole table, GET of the
// gateway's health, GET of its keys and GET of a workspace's CA certificate. It is the one place that maps the gateway's errors to statuses.
func (g *Gateway) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT "+egressapi.TablePath, func(w http.ResponseWriter, r *http.Request) {
		var t egressapi.Table
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxTable))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&t); err != nil {
			answerError(w, http.StatusBadRequest, "the table could not be read: "+err.Error())
			return
		}
		switch err := g.SetTable(t); {
		case errors.Is(err, ErrInvalid):
			answerError(w, http.StatusBadRequest, err.Error())
		case err != nil:
			answerError(w, http.StatusServiceUnavailable, err.Error())
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("GET "+egressapi.HealthPath, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, g.Health())
	})
	mux.HandleFunc("GET "+egressapi.KeysPath, func(w http.ResponseWriter, _ *http.Request) {
		answer(w, http.StatusOK, egressapi.Keys{Keys: g.Keys()})
	})
	mux.HandleFunc("GET "+egressapi.AuthorityPattern, func(w http.ResponseWriter, r *http.Request) {
		cert, ok := g.Authority(r.PathValue("id"))
		if !ok {
			answerError(w, http.StatusNotFound, "the gateway holds no CA for the workspace")
			return
		}
		answer(w, http.StatusOK, egressapi.Authority{Certificate: string(cert)})
	})
	mux.HandleFunc("GET "+egressapi.RecordsPath, func(w http.ResponseWriter, r *http.Request) {
		after, ok := recordsSeq(w, r, "after")
		if !ok {
			return
		}
		answer(w, http.StatusOK, g.records.after(r.URL.Query().Get("epoch"), after))
	})
	mux.HandleFunc("DELETE "+egressapi.RecordsPath, func(w http.ResponseWriter, r *http.Request) {
		through, ok := recordsSeq(w, r, "through")
		if !ok {
			return
		}
		g.records.forget(r.URL.Query().Get("epoch"), through)
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}

// recordsSeq reads the sequence the query names, or answers 400.
func recordsSeq(w http.ResponseWriter, r *http.Request, name string) (int64, bool) {
	n, err := strconv.ParseInt(r.URL.Query().Get(name), 10, 64)
	if err != nil || n < 0 {
		answerError(w, http.StatusBadRequest, "the query's "+name+" is not a sequence number")
		return 0, false
	}
	return n, true
}

func answerError(w http.ResponseWriter, status int, msg string) {
	answer(w, status, egressapi.ErrorAnswer{Message: msg})
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
