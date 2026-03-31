package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/labstack/echo"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type User struct {
	ID        uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	Name      string    `json:"name"`
	APIkey    string    `gorm:"uniqueIndex;size;255" json:"api_key"`
	CreatedAt time.Time `json:"created_at"`
}

type RateLimit struct {
	Key         string `gorm:"primaryKey;size:255"`
	Count       int
	WindowStart time.Time `gorm:"index"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func initDb() *gorm.DB {
	dsn := os.Getenv("DATABASE_URL")
	// dsn := "host=localhost user=postgres password=1234 dbname=testdb port=5432 sslmode=disable TimeZone=Asia/Kolkata"
	var db *gorm.DB
	var err error

	for i := 0; i < 10; i++ {
		db, err = gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err == nil {
			log.Println("✅ Connected to database")
			db.AutoMigrate(&User{}, &RateLimit{})
			return db
		}

		log.Println("⏳ Waiting for database...", err)
		time.Sleep(2 * time.Second)
	}

	log.Fatal("❌ Could not connect to database after retries")
	return db
}

func generateAPIKey() string {
	bytes := make([]byte, 16)
	_, _ = rand.Read(bytes)
	return "API-" + hex.EncodeToString(bytes)
}

//Rate limiter main logic

func RateLimiter(db *gorm.DB, limit int, window time.Duration, exceedStatus int) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			key := c.Request().Header.Get("X-API-Key")
			if key == "" {
				return c.JSON(http.StatusUnauthorized, echo.Map{
					"error": "missing api key",
				})
			}
			now := time.Now().UTC()
			var rl RateLimit
			err := db.First(&rl, "key=?", key).Error
			if err != nil && err != gorm.ErrRecordNotFound {
				return c.JSON(http.StatusInternalServerError, echo.Map{
					"error": "Database error",
				})
			}
			if err == gorm.ErrRecordNotFound || now.Sub(rl.WindowStart) >= window {
				// effectively what we are doing here is checking if the diff between the last time the api key was refreshed and current_time is greater than
				// the window duration we reset(like it is like we are checking can we entertain the request of reshing the limit on the api key or not)
				rl = RateLimit{
					Key:         key,
					Count:       1,
					WindowStart: now,
					CreatedAt:   now,
					UpdatedAt:   now,
				}
				db.Save(&rl)
				return next(c)
			}
			// limit exceeed
			if rl.Count >= limit {
				// if limit exceeded then we are syaing retry after the (no of seconds left before we can again apply for a refresh of the api limit)
				// windowduration - timepassedtillnowfromlastrefresh
				retryAfter := int(window.Seconds()) - int(now.Sub(rl.WindowStart).Seconds())
				c.Response().Header().Set("Retry-After", fmt.Sprint(retryAfter))
				return c.JSON(exceedStatus, echo.Map{
					"error":       "rate limit exceeded",
					"retry_after": retryAfter,
					"status":      exceedStatus,
				})
			}
			rl.Count++
			db.Save(&rl)
			return next(c)
		}
	}
}

func main() {
	db := initDb()
	e := echo.New()
	e.POST("/signup", func(c echo.Context) error {
		type SignupRequest struct {
			Name string `json:"name"`
		}
		req := new(SignupRequest)
		if err := c.Bind(&req); err != nil || strings.TrimSpace(req.Name) == "" {
			return c.JSON(http.StatusBadRequest, echo.Map{
				"error": "name is required",
			})
		}
		apiKey := generateAPIKey()
		user := User{
			Name:   strings.TrimSpace(req.Name),
			APIkey: apiKey,
		}
		db.Create(&user)
		return c.JSON(http.StatusOK, echo.Map{
			"message": "User Created Successfully",
			"api_key": apiKey,
		})
	})
	rateLimit := RateLimiter(db, 15, 15*time.Second, http.StatusForbidden)
	e.GET("/data", func(c echo.Context) error {
		log.Println("Request accepted")
		return c.JSON(http.StatusOK, echo.Map{
			"message": "Welcome to the data api",
			"time":    time.Now().Format(time.RFC3339),
		})
	}, rateLimit)
	e.Logger.Fatal(e.Start(":8080"))
}
