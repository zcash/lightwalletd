// Copyright (c) 2026 The Zcash developers
// Distributed under the MIT software license, see the accompanying
// file COPYING or https://www.opensource.org/licenses/mit-license.php .
package common

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDarksideStagingRejectsHTTPFailures(t *testing.T) {
	oldState := state
	state = darksideState{resetted: true}
	t.Cleanup(func() { state = oldState })
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
		if err := DarksideStageBlocks(server.URL); err == nil {
			t.Errorf("blocks accepted HTTP %d", status)
		}
		if err := DarksideStageTransactionsURL(100, server.URL); err == nil {
			t.Errorf("transactions accepted HTTP %d", status)
		}
		server.Close()
	}
}
