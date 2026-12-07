package main

import (
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// WsConn models a ws connection
// It's optimized to either send a JSON array of objects
// or send an immediate JSON object
type wsConn struct {
	sync.Mutex
	conn   *websocket.Conn
	buffer []JSONChangeMessage

	Name    string
	closing bool
}

// NewWSConn creates a new wsConn handler
func newWSConn(conn *websocket.Conn) *wsConn {
	ws := &wsConn{sync.Mutex{}, conn, nil, "error: uninitialized", false}
	return ws
}

// writeJSON sends a new object in the array, to be sent later
func (ws *wsConn) writeJSON(msg JSONChangeMessage) {
	ws.Lock()
	defer ws.Unlock()

	if ws.closing {
		return
	}

	// if nothing was buffered yet, schedule a flush for later
	if ws.buffer == nil {
		time.AfterFunc(MessageSendInterval, func() {
			ws.Flush()
		})
	}

	// add to buffer
	ws.buffer = append(ws.buffer, msg)
}

// writeImmediateJSON sends a new object immediately (no buffering)
func (ws *wsConn) writeImmediateJSON(msg interface{}) {
	ws.Lock()
	defer ws.Unlock()

	if ws.closing || ws.conn == nil {
		return
	}

	err := ws.conn.WriteJSON(msg)
	if err != nil {
		log.Errorf("%s: error %s", ws.Name, err.Error())
	}
}

func (ws *wsConn) close() {
	ws.Lock()
	defer ws.Unlock()

	log.Debug("WS closing ", ws.Name)
	ws.closing = true
	ws.buffer = nil
	ws.conn = nil
}

func (ws *wsConn) Flush() {
	ws.Lock()
	defer ws.Unlock()

	if ws.closing || ws.conn == nil || len(ws.buffer) == 0 {
		ws.buffer = nil
		return
	}

	log.Debug("WS flush ", ws.Name, ", len=", len(ws.buffer))
	buf := ws.buffer
	ws.buffer = nil

	if err := ws.conn.WriteJSON(buf); err != nil {
		log.Errorf("%s: error %s", ws.Name, err.Error())
	}
}
