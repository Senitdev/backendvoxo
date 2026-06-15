// --- STRUCTURES & MODÈLES ---
package main

import (
	"database/sql"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	_ "github.com/mattn/go-sqlite3"
)

// --- STRUCTURES & MODÈLES ---

type User struct {
	ID                 int64  `json:"id"`
	Phone              string `json:"phone" binding:"required"`
	Name               string `json:"name" binding:"required"`
	LastActive         string `json:"lastActive,omitempty"`
	Status             string `json:"status,omitempty"`
	IsSpeakingRightNow bool   `json:"isSpeakingRightNow,omitempty"`
}

type Client struct {
	conn  *websocket.Conn
	phone string
}

type Room struct {
	sync.RWMutex
	clients map[*Client]bool
}

var (
	rooms      = make(map[string]*Room)
	roomsMutex sync.Mutex
	db         *sql.DB
	upgrader   = websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}
)

func main() {
	var err error
	// 1. Initialisation Base de données
	db, err = sql.Open("sqlite3", "./voxo.db")
	if err != nil {
		log.Fatal("Échec ouverture DB:", err)
	}
	defer db.Close()
	createTables()

	// 2. Initialisation du Routeur Gin
	r := gin.Default()
	// 👈 AJOUTE CES DEUX LIGNES ICI :
	r.RedirectTrailingSlash = false // Empêche Gin de renvoyer un 301 s'il y a un slash en trop/en moins
	r.RedirectFixedPath = false     // Empêche Gin de tenter de corriger l'URL avec une redirection

	// ... tes middlewares CORS et tes routes
	r.GET("/ws/talkie", handleTalkieWebSocket)
	r.GET("/ws/talkie/", handleTalkieWebSocket) //

	// 3. Définition des Routes API
	api := r.Group("/api")
	{
		api.POST("/register", handleRegister)
		api.GET("/search", handleSearchFriend)
		api.GET("/users", handleGetAllUsers)
		api.POST("/contacts/sync", handleSearchContacts)
	}

	// 4. Route WebSocket
	r.GET("/ws/talkie", handleTalkieWebSocket)

	// 5. Port dynamique pour Render
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Printf("Serveur VOXO démarré sur le port %s...", port)
	r.Run(":" + port)
}

// CORRECTION : Ajout de la fonction createTables manquante
func createTables() {
	query := `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		phone TEXT UNIQUE,
		name TEXT
	);`
	_, err := db.Exec(query)
	if err != nil {
		log.Fatal("Échec création table users:", err)
	}
}

// --- LOGIQUE API HTTP (AVEC GIN) ---

func handleRegister(c *gin.Context) {
	var u User
	if err := c.ShouldBindJSON(&u); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Données invalides ou manquantes"})
		return
	}

	stmt, _ := db.Prepare("INSERT OR IGNORE INTO users(phone, name) VALUES(?, ?)")
	_, err := stmt.Exec(u.Phone, u.Name)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erreur lors de l'enregistrement"})
		return
	}

	c.JSON(http.StatusCreated, gin.H{"status": "Utilisateur créé avec succès"})
}

func handleGetAllUsers(c *gin.Context) {
	rows, err := db.Query("SELECT id, phone, name FROM users")
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erreur lors de la récupération des utilisateurs"})
		return
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Phone, &u.Name); err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Erreur lors de la lecture des données"})
			return
		}
		u.LastActive = "12h"
		u.Status = "en ligne"
		users = append(users, u)
	}
	c.JSON(http.StatusOK, users)
}

func handleSearchFriend(c *gin.Context) {
	phone := c.Query("phone")
	if phone == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Le paramètre 'phone' est requis"})
		return
	}

	var u User
	err := db.QueryRow("SELECT id, phone, name FROM users WHERE phone = ?", phone).Scan(&u.ID, &u.Phone, &u.Name)

	if err == sql.ErrNoRows {
		c.JSON(http.StatusNotFound, gin.H{"error": "Utilisateur introuvable"})
		return
	} else if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, u)
}

func handleSearchContacts(c *gin.Context) {
	var phoneNumbers []string
	if err := c.ShouldBindJSON(&phoneNumbers); err != nil {
		c.JSON(400, gin.H{"error": "Format de données invalide"})
		return
	}

	if len(phoneNumbers) == 0 {
		c.JSON(200, []User{})
		return
	}

	var conditions []string
	var queryArgs []interface{}

	for _, rawPhone := range phoneNumbers {
		cleaned := strings.ReplaceAll(rawPhone, " ", "")
		cleaned = strings.ReplaceAll(cleaned, "+", "")

		if len(cleaned) >= 9 {
			cleaned = cleaned[len(cleaned)-9:]
		}

		if cleaned != "" {
			conditions = append(conditions, "phone LIKE ?")
			queryArgs = append(queryArgs, "%"+cleaned)
		}
	}

	if len(conditions) == 0 {
		c.JSON(200, []User{})
		return
	}

	query := "SELECT id, name, phone FROM users WHERE " + strings.Join(conditions, " OR ")

	rows, err := db.Query(query, queryArgs...)
	if err != nil {
		c.JSON(500, gin.H{"error": "Erreur lors de la recherche en base de données"})
		return
	}
	defer rows.Close()

	var registeredUsers []User
	seen := make(map[string]bool)

	for rows.Next() {
		var u User
		u.LastActive = "12h"
		u.Status = "AVAILABLE"
		if err := rows.Scan(&u.ID, &u.Name, &u.Phone); err == nil {
			if !seen[u.Phone] {
				seen[u.Phone] = true
				registeredUsers = append(registeredUsers, u)
			}
		}
	}

	c.JSON(200, registeredUsers)
}

// --- LOGIQUE WEBSOCKET (TEMPS RÉEL) ---

func handleTalkieWebSocket(c *gin.Context) {
	sender := c.Query("sender")
	receiver := c.Query("receiver")
	groupRoom := c.Query("room_id")

	var roomID string

	if groupRoom != "" {
		roomID = groupRoom
	} else if sender != "" && receiver != "" {
		phones := []string{sender, receiver}
		sort.Strings(phones)
		roomID = "duo_" + strings.Join(phones, "_")
	} else {
		c.String(http.StatusBadRequest, "Paramètres de communication invalides")
		return
	}

	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	client := &Client{conn: ws, phone: sender}

	roomsMutex.Lock()
	if rooms[roomID] == nil {
		rooms[roomID] = &Room{
			clients: make(map[*Client]bool),
		}
	}
	targetRoom := rooms[roomID]
	roomsMutex.Unlock()

	targetRoom.Lock()
	targetRoom.clients[client] = true
	targetRoom.Unlock()

	log.Printf("[%s] connecté à la salle: %s", sender, roomID)

	// CORRECTION : Lancement du mécanisme Ping automatique (Heartbeat) pour Render
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			if err := ws.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}()

	// CORRECTION : Fermeture et nettoyage de la fonction defer (qui était tronquée)
	defer func() {
		targetRoom.Lock()
		delete(targetRoom.clients, client)
		clientCount := len(targetRoom.clients)
		targetRoom.Unlock()

		if clientCount == 0 {
			roomsMutex.Lock()
			delete(rooms, roomID)
			roomsMutex.Unlock()
		}

		ws.Close()
		log.Printf("[%s] déconnecté", sender)
	}()

	// CORRECTION : Ajout de la boucle finale de redistribution des messages/audio
	for {
		messageType, payload, err := ws.ReadMessage()
		if err != nil {
			break
		}

		// Envoi de la donnée reçue à tous les autres membres de la salle
		targetRoom.RLock()
		for c := range targetRoom.clients {
			if c != client { // Éviter de renvoyer le message à l'expéditeur
				_ = c.conn.WriteMessage(messageType, payload)
			}
		}
		targetRoom.RUnlock()
	}
}
