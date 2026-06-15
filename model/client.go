package model

import "github.com/gorilla/websocket"

type Client struct {
	conn  *websocket.Conn
	phone string
	room  string // Peut être un "group_id" ou un "duo_id"
}
