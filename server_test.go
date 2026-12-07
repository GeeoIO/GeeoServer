package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"geeo.io/GeeoServer/quad"
	jwt "github.com/dgrijalva/jwt-go"
	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
)

func makeTestToken(t *testing.T, agentID, viewID string, caps map[string]interface{}) string {
	t.Helper()
	SecretKey = "test-secret"
	tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"agentId":          agentID,
		"viewId":           viewID,
		"publicProperties": map[string]interface{}{"role": "tester"},
		"caps":             caps,
	})
	s, err := tok.SignedString([]byte(SecretKey))
	if err != nil {
		t.Fatalf("failed to sign token: %v", err)
	}
	return s
}

func TestDBRemoveAirBeaconAndUnpositionedView(t *testing.T) {
	db := NewGeeoDB(newNullPersister(), 2)

	// Unpositioned view removal must clean up db.v
	db.addView("v1", nil)
	db.removeView("v1")
	db.RLock()
	_, viewExists := db.v["v1"]
	db.RUnlock()
	if viewExists {
		t.Fatal("expected unpositioned view to be deleted from db.v")
	}

	// AirBeacon removal must clean up db.ab and allow re-adding the same ID
	rect := quad.NewRect(0, 0, 1, 1)
	db.addAirBeacon("ab1", &rect, map[string]interface{}{"k": "v"}, nil)
	db.removeAirBeacon("ab1")
	if _, exists := db.getAirBeacon("ab1"); exists {
		t.Fatal("expected airbeacon to be deleted from db.ab")
	}
	db.addAirBeacon("ab1", &rect, map[string]interface{}{"k": "v2"}, nil)
	if _, exists := db.getAirBeacon("ab1"); !exists {
		t.Fatal("expected airbeacon to be re-added after removal")
	}
}

func TestJWTTokenDefaults(t *testing.T) {
	tokStr := makeTestToken(t, "a1", "v1", map[string]interface{}{
		"produce":         true,
		"consume":         true,
		"createAirBeacon": true,
	})
	tok, err := parseJWTToken(tokStr)
	if err != nil {
		t.Fatalf("unexpected parse error: %v", err)
	}
	if tok.Capabilities.MaxView != [2]float64{1, 1} {
		t.Fatalf("expected default MaxView [1,1], got %v", tok.Capabilities.MaxView)
	}
	if tok.Capabilities.MaxAirBeacon != [2]float64{1, 1} {
		t.Fatalf("expected default MaxAirBeacon [1,1], got %v", tok.Capabilities.MaxAirBeacon)
	}
}

func TestHTTPRouterAuthAndCRUD(t *testing.T) {
	db := NewGeeoDB(newNullPersister(), 2)
	wsh := NewWSRouter(db, nil)
	r := mux.NewRouter()
	NewHTTPRouter(r.PathPrefix("/api").Subrouter(), db, wsh)

	// 1. Valid token WITHOUT http cap must return 401 and not panic
	noHTTPToken := makeTestToken(t, "a1", "v1", map[string]interface{}{
		"produce": true,
		"http":    false,
	})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/POI", strings.NewReader(`{"poi_id":"p1","pos":[1,2]}`))
	req.Header.Set("X-GEEO-TOKEN", noHTTPToken)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without http cap, got %d", rec.Code)
	}

	// 2. Token with http cap but WITHOUT createAirBeacon must return 403
	noABToken := makeTestToken(t, "a1", "v1", map[string]interface{}{
		"http":            true,
		"createAirBeacon": false,
	})
	req = httptest.NewRequest(http.MethodPost, "/api/v1/airbeacon", strings.NewReader(`{"ab_id":"b1","pos":[0,0,1,1]}`))
	req.Header.Set("X-GEEO-TOKEN", noABToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 without createAirBeacon cap, got %d", rec.Code)
	}

	// 3. Full HTTP token: create, duplicate conflict, bad request, delete POI
	fullToken := makeTestToken(t, "a1", "v1", map[string]interface{}{
		"http":            true,
		"createPOI":       true,
		"createAirBeacon": true,
	})

	// Missing pos -> 400
	req = httptest.NewRequest(http.MethodPost, "/api/v1/POI", strings.NewReader(`{"poi_id":"p1"}`))
	req.Header.Set("X-GEEO-TOKEN", fullToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing pos, got %d", rec.Code)
	}

	// Create POI -> 201 with JSONPOI body
	req = httptest.NewRequest(http.MethodPost, "/api/v1/POI", strings.NewReader(`{"poi_id":"p1","pos":[1,2],"publicData":{"name":"cafe"}}`))
	req.Header.Set("X-GEEO-TOKEN", fullToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201 creating POI, got %d: %s", rec.Code, rec.Body.String())
	}
	var poiResp JSONPOI
	if err := json.Unmarshal(rec.Body.Bytes(), &poiResp); err != nil {
		t.Fatalf("failed to decode POI response: %v", err)
	}
	if poiResp.ID == nil || *poiResp.ID != "p1" || poiResp.Pos == nil || *poiResp.Pos != (quad.Point{1, 2}) {
		t.Fatalf("unexpected POI response: %+v", poiResp)
	}

	// Duplicate POI -> 409
	req = httptest.NewRequest(http.MethodPost, "/api/v1/POI", strings.NewReader(`{"poi_id":"p1","pos":[1,2]}`))
	req.Header.Set("X-GEEO-TOKEN", fullToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409 for duplicate POI, got %d", rec.Code)
	}

	// Delete POI -> 200
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/POI", strings.NewReader(`{"poi_id":"p1"}`))
	req.Header.Set("X-GEEO-TOKEN", fullToken)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 deleting POI, got %d", rec.Code)
	}

	// Create, delete, and re-create AirBeacon
	for i := 0; i < 2; i++ {
		req = httptest.NewRequest(http.MethodPost, "/api/v1/airbeacon", strings.NewReader(`{"ab_id":"b1","pos":[0,0,1,1]}`))
		req.Header.Set("X-GEEO-TOKEN", fullToken)
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("iteration %d: expected 201 creating AirBeacon, got %d", i, rec.Code)
		}
		var abResp JSONAirBeacon
		if err := json.Unmarshal(rec.Body.Bytes(), &abResp); err != nil || abResp.ID == nil || *abResp.ID != "b1" {
			t.Fatalf("iteration %d: unexpected AirBeacon response: %s", i, rec.Body.String())
		}

		req = httptest.NewRequest(http.MethodDelete, "/api/v1/airbeacon", strings.NewReader(`{"ab_id":"b1"}`))
		req.Header.Set("X-GEEO-TOKEN", fullToken)
		rec = httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("iteration %d: expected 200 deleting AirBeacon, got %d", i, rec.Code)
		}
	}
}

func TestWSValidationNilCreatorAndConcurrency(t *testing.T) {
	origInterval := MessageSendInterval
	MessageSendInterval = 30 * time.Millisecond
	defer func() { MessageSendInterval = origInterval }()

	db := NewGeeoDB(newNullPersister(), 2)
	wsh := NewWSRouter(db, nil)

	// Add a system POI (nil creator) to verify WS removePOI doesn't panic or delete it
	sysPt := quad.NewPoint(0.5, 0.5)
	db.addPOI("sys-poi", &sysPt, map[string]interface{}{"sys": true}, nil)

	up := websocket.Upgrader{CheckOrigin: func(r *http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(wsh.handle(up)))
	defer srv.Close()

	tok := makeTestToken(t, "agent1", "view1", map[string]interface{}{
		"produce":         true,
		"consume":         true,
		"createPOI":       true,
		"createAirBeacon": true,
		"maxView":         [2]float64{10, 10},
		"maxAirBeacon":    [2]float64{10, 10},
	})

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "?token=" + tok
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("failed to dial ws: %v", err)
	}
	defer func() {
		conn.Close()
		srv.Close()
	}()

	// Send invalid command (createPOI missing pos) -> should get error JSON and NOT panic
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"createPOI":{"poi_id":"bad"}}`)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read error response failed: %v", err)
	}
	if !bytes.Contains(msg, []byte(`"error"`)) {
		t.Fatalf("expected error JSON, got: %s", string(msg))
	}

	// Attempt to remove system POI (nil creator) -> should not panic and POI must remain
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"removePOI":{"poi_id":"sys-poi"}}`)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	// Move view & agent, update publicData
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"viewPosition":[0,0,2,2],"agentPosition":[0.5,0.5]}`)); err != nil {
		t.Fatalf("write failed: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"publicData":{"hp":100}}`)); err != nil {
		t.Fatalf("write failed: %v", err)
	}

	conn.SetReadDeadline(time.Now().Add(time.Second))
	_, batch, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("failed reading batch: %v", err)
	}
	if !bytes.Contains(batch, []byte(`"sys-poi"`)) || !bytes.Contains(batch, []byte(`"agent1"`)) {
		t.Fatalf("expected sys-poi and agent1 in view batch, got: %s", string(batch))
	}
	if _, exists := db.getPOI("sys-poi"); !exists {
		t.Fatal("system POI with nil creator should not have been removed by agent1")
	}
}

func TestBoltDBPersisterReloadSync(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	p1 := newBoltDBPersister(dbPath)
	db1 := NewGeeoDB(p1, 2)

	pt := quad.NewPoint(10, 20)
	rect := quad.NewRect(0, 0, 5, 5)
	db1.addPOI("p1", &pt, map[string]interface{}{"a": 1}, nil)
	db1.addAirBeacon("ab1", &rect, map[string]interface{}{"b": 2}, nil)
	p1.close()

	p2 := newBoltDBPersister(dbPath)
	defer p2.close()
	db2 := NewGeeoDB(p2, 2)

	if _, ok := db2.getPOI("p1"); !ok {
		t.Fatal("expected p1 to be loaded synchronously from BoltDB")
	}
	if _, ok := db2.getAirBeacon("ab1"); !ok {
		t.Fatal("expected ab1 to be loaded synchronously from BoltDB")
	}
}

func TestWSConnConcurrentFlushAndClose(t *testing.T) {
	// Exercise writeJSON/Flush/close concurrency under -race with a nil-safe close
	wc := newWSConn(nil)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			wc.writeJSON(map[string]string{"agent_id": "a"})
			wc.Flush()
		}()
	}
	wc.close()
	wg.Wait()
}
