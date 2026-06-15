package main

import (
	"database/sql"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	_ "github.com/mattn/go-sqlite3"
)

// --- STRUCTURES & MODÈLES ---

type User struct {
	ID                 int64  `json:"id"`
	Phone              string `json:"phone" binding:"required"` // Gin validera automatiquement la présence du champ
	Name               string `json:"name" binding:"required"`
	LastActive         string `json:"lastActive,omitempty"`         // Optionnel, peut être utilisé pour afficher la dernière activité d'un utilisateur
	Status             string `json:"status,omitempty"`             // Optionnel, peut être utilisé pour afficher le statut en ligne/hors ligne d'un utilisateur
	IsSpeakingRightNow bool   `json:"isSpeakingRightNow,omitempty"` // Optionnel, peut être utilisé pour indiquer si l'utilisateur parle actuellement dans une conversation en temps réel
}

type Client struct {
	conn  *websocket.Conn
	phone string
}

// Une structure de salle avec son propre verrou indépendant (Plus de ralentissement global !)
type Room struct {
	sync.RWMutex
	clients map[*Client]bool
}

var (
	rooms      = make(map[string]*Room)
	roomsMutex sync.Mutex // Sert uniquement à la création/suppression d'une salle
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
	// Utilise gin.Default() qui inclut déjà des logs clairs et la gestion des crashs (Recovery)
	r := gin.Default()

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
	// pour éviter que Windows/Mac n'écoute que sur l'adresse locale IPv6 (::)
	address := "0.0.0.0:8080"
	log.Println("Serveur VOXO (Framework Gin) démarré sur le port 8080...")
	r.Run(address)
}

// --- LOGIQUE API HTTP (AVEC GIN) ---

// Inscription
func handleRegister(c *gin.Context) {
	var u User
	// ShouldBindJSON analyse le corps de la requête et valide les contraintes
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

// GET ALL USERS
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

// Recherche d'ami
func handleSearchFriend(c *gin.Context) {
	// Gin récupère les paramètres d'URL de façon très simple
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

	// Renvoie directement l'objet sérialisé en JSON
	c.JSON(http.StatusOK, u)
}

// rechercher des contacts
func handleSearchContacts(c *gin.Context) {
	var phoneNumbers []string

	// 1. Récupération des numéros envoyés par l'application Android
	if err := c.ShouldBindJSON(&phoneNumbers); err != nil {
		c.JSON(400, gin.H{"error": "Format de données invalide"})
		return
	}

	if len(phoneNumbers) == 0 {
		c.JSON(200, []User{})
		return
	}

	// 2. Préparation de la requête SQL dynamique
	// Au lieu de "WHERE phone IN (?, ?)", on va lier plusieurs conditions OR avec LIKE
	var conditions []string
	var queryArgs []interface{}

	for _, rawPhone := range phoneNumbers {
		// Nettoyage de sécurité (enlève les espaces s'il en reste)
		cleaned := strings.ReplaceAll(rawPhone, " ", "")
		cleaned = strings.ReplaceAll(cleaned, "+", "")

		// On garde uniquement les 9 derniers chiffres (standard pour le Sénégal/Afrique de l'Ouest)
		// Exemple : "+221760100630" devient "760100630"
		if len(cleaned) >= 9 {
			cleaned = cleaned[len(cleaned)-9:]
		}

		if cleaned != "" {
			// Signifie : cherche un numéro qui se termine par ces 9 chiffres
			conditions = append(conditions, "phone LIKE ?")
			queryArgs = append(queryArgs, "%"+cleaned)
		}
	}

	// Si après filtrage aucun numéro n'est valide
	if len(conditions) == 0 {
		c.JSON(200, []User{})
		return
	}

	// Assemblage final : SELECT ... WHERE phone LIKE ? OR phone LIKE ? OR ...
	query := "SELECT id, name, phone FROM users WHERE " + strings.Join(conditions, " OR ")

	// 3. Exécution de la recherche sur la base SQLite
	rows, err := db.Query(query, queryArgs...)
	if err != nil {
		c.JSON(500, gin.H{"error": "Erreur lors de la recherche en base de données"})
		return
	}
	defer rows.Close()

	// 4. Lecture des correspondances trouvées
	var registeredUsers []User
	// Pour éviter les doublons dans la réponse si un numéro matche deux fois par erreur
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

	// 5. Renvoi des profils valides à l'application Android
	c.JSON(200, registeredUsers)
}

// --- LOGIQUE WEBSOCKET (TEMPS RÉEL) ---

func handleTalkieWebSocket(c *gin.Context) {
	sender := c.Query("sender")
	receiver := c.Query("receiver") // Optionnel si c'est un groupe direct
	groupRoom := c.Query("room_id") // Optionnel si c'est un duo

	var roomID string

	// Gestion intelligente de l'identifiant de la salle
	if groupRoom != "" {
		roomID = groupRoom
	} else if sender != "" && receiver != "" {
		// Duo type "ten ten" : on trie les numéros pour stabiliser l'ID unique du canal
		phones := []string{sender, receiver}
		sort.Strings(phones)
		roomID = "duo_" + strings.Join(phones, "_")
	} else {
		c.String(http.StatusBadRequest, "Paramètres de communication invalides")
		return
	}

	// Connexion au WebSocket
	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}

	client := &Client{conn: ws, phone: sender}

	// Récupérer ou créer la salle de manière sécurisée
	roomsMutex.Lock()
	if rooms[roomID] == nil {
		rooms[roomID] = &Room{
			clients: make(map[*Client]bool),
		}
	}
	targetRoom := rooms[roomID]
	roomsMutex.Unlock()

	// Ajouter le client à sa salle dédiée
	targetRoom.Lock()
	targetRoom.clients[client] = true
	targetRoom.Unlock()

	log.Printf("[%s] connecté à la salle: %s", sender, roomID)

	defer func() {
		targetRoom.Lock()
		delete(targetRoom.clients, client)
		clientCount := len(targetRoom.clients)
		targetRoom.Unlock()

		// Si la salle est vide, on la nettoie de la mémoire globale
		if clientCount == 0 {
			roomsMutex.Lock()
			delete(rooms, roomID)
			roomsMutex.Unlock()
		}

		ws.Close()
		log.Printf("[%s] déconnecté", sender)
	}()

	// Boucle de transmission audio
	for {
		messageType, payload, err := ws.ReadMessage()
		if err != nil {
			break
		}

		// On verrouille UNIQUEMENT cette salle en lecture pour diffuser le son
		targetRoom.RLock()
		for c := range targetRoom.clients {
			if c != client {
				_ = c.conn.WriteMessage(messageType, payload)
			}
		}
		targetRoom.RUnlock()
	}
}

// --- INITIALISATION SQLITE ---
func createTables() {
	queries := []string{
		`CREATE TABLE IF NOT EXISTS users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			phone TEXT UNIQUE NOT NULL,
			name TEXT NOT NULL,
			status TEXT,
			lastactive DATETIME
		);`,
	}
	for _, query := range queries {
		_, err := db.Exec(query)
		if err != nil {
			log.Fatalf("Erreur création table: %v", err)
		}
	}
}
