package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/joho/godotenv"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

//
// ===== Models =====
//

type Field struct {
	ID       string   `json:"id" bson:"id"`
	Type     string   `json:"type" bson:"type"` // text | multiple_choice | checkbox | rating
	Label    string   `json:"label" bson:"label"`
	Required bool     `json:"required" bson:"required"`
	Min      *int     `json:"min,omitempty" bson:"min,omitempty"` // rating only
	Max      *int     `json:"max,omitempty" bson:"max,omitempty"` // rating only
	Options  []string `json:"options,omitempty" bson:"options,omitempty"`
}

type Form struct {
	ID        primitive.ObjectID `json:"id" bson:"_id,omitempty"`
	Title     string             `json:"title" bson:"title"`
	Fields    []Field            `json:"fields" bson:"fields"`
	CreatedAt time.Time          `json:"createdAt" bson:"createdAt"`
	UpdatedAt time.Time          `json:"updatedAt" bson:"updatedAt"`
}

type Response struct {
	ID        primitive.ObjectID     `json:"id" bson:"_id,omitempty"`
	FormID    primitive.ObjectID     `json:"formId" bson:"formId"`
	Answers   map[string]interface{} `json:"answers" bson:"answers"` // fieldID -> value
	CreatedAt time.Time              `json:"createdAt" bson:"createdAt"`
}

type Analytics struct {
	Count         int64                        `json:"count"`
	Distributions map[string]map[string]int64  `json:"distributions"` // fieldID -> value -> count
	AvgRatings    map[string]float64           `json:"avgRatings"`     // fieldID -> avg
}

//
// ===== Globals =====
//

var (
	db    *mongo.Database
	forms *mongo.Collection
	resps *mongo.Collection
)

//
// ===== Helpers =====
//

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func validateFormPayload(f *Form) error {
	if f.Title == "" {
		return fmt.Errorf("title is required")
	}
	for i, fld := range f.Fields {
		if fld.ID == "" {
			return fmt.Errorf("fields[%d].id is required", i)
		}
		if fld.Type == "" {
			return fmt.Errorf("fields[%d].type is required", i)
		}
		if fld.Label == "" {
			return fmt.Errorf("fields[%d].label is required", i)
		}
		switch fld.Type {
		case "text":
			// ok
		case "multiple_choice", "checkbox":
			if len(fld.Options) == 0 {
				return fmt.Errorf("fields[%d].options required for %s", i, fld.Type)
			}
		case "rating":
			if fld.Min != nil && fld.Max != nil && *fld.Min > *fld.Max {
				return fmt.Errorf("fields[%d].min cannot be greater than max", i)
			}
		default:
			return fmt.Errorf("fields[%d].type invalid", i)
		}
	}
	return nil
}

func validateAnswers(fields []Field, answers map[string]interface{}) error {
	// Build option sets for fast checks
	optSets := map[string]map[string]bool{}
	for _, f := range fields {
		if f.Type == "multiple_choice" || f.Type == "checkbox" {
			m := map[string]bool{}
			for _, o := range f.Options {
				m[o] = true
			}
			optSets[f.ID] = m
		}
	}

	for _, f := range fields {
		val, ok := answers[f.ID]
		if f.Required && !ok {
			return fmt.Errorf("field %q is required", f.Label)
		}
		if !ok {
			continue // not required, not provided
		}

		switch f.Type {
		case "text":
			if _, ok := val.(string); !ok {
				return fmt.Errorf("field %q must be text", f.Label)
			}
		case "multiple_choice":
			s, ok := val.(string)
			if !ok {
				return fmt.Errorf("field %q must be a string option", f.Label)
			}
			if !optSets[f.ID][s] {
				return fmt.Errorf("invalid option for %q", f.Label)
			}
		case "checkbox":
			arr, ok := val.([]interface{})
			if !ok {
				return fmt.Errorf("field %q must be an array", f.Label)
			}
			for _, it := range arr {
				if !optSets[f.ID][fmt.Sprint(it)] {
					return fmt.Errorf("invalid checkbox option for %q", f.Label)
				}
			}
		case "rating":
			n, ok := val.(float64) // JSON numbers decode to float64
			if !ok {
				return fmt.Errorf("field %q must be a number", f.Label)
			}
			if f.Min != nil && n < float64(*f.Min) {
				return fmt.Errorf("field %q must be >= %d", f.Label, *f.Min)
			}
			if f.Max != nil && n > float64(*f.Max) {
				return fmt.Errorf("field %q must be <= %d", f.Label, *f.Max)
			}
		default:
			return fmt.Errorf("unsupported field type %q", f.Type)
		}
	}
	return nil
}

func computeAnalytics(ctx context.Context, form Form) (Analytics, error) {
	out := Analytics{
		Count:         0,
		Distributions: map[string]map[string]int64{},
		AvgRatings:    map[string]float64{},
	}
	// init distribution maps for fields that need them
	for _, f := range form.Fields {
		switch f.Type {
		case "text", "multiple_choice", "checkbox":
			out.Distributions[f.ID] = map[string]int64{}
		}
	}

	cur, err := resps.Find(ctx, bson.M{"formId": form.ID})
	if err != nil {
		return out, err
	}
	defer cur.Close(ctx)

	// rating sums to compute average
	ratingSums := map[string]float64{}
	ratingCounts := map[string]int64{}

	for cur.Next(ctx) {
		var r Response
		if err := cur.Decode(&r); err != nil {
			return out, err
		}
		out.Count++

		// per-field crunch
		for _, f := range form.Fields {
			val, ok := r.Answers[f.ID]
			if !ok {
				continue
			}
			switch f.Type {
			case "text":
				s, ok := val.(string)
				if ok {
					out.Distributions[f.ID][s]++
				}
			case "multiple_choice":
				s, ok := val.(string)
				if ok {
					out.Distributions[f.ID][s]++
				}
			case "checkbox":
				arr, ok := val.([]interface{})
				if ok {
					for _, it := range arr {
						out.Distributions[f.ID][fmt.Sprint(it)]++
					}
				}
			case "rating":
				num, ok := val.(float64)
				if ok {
					ratingSums[f.ID] += num
					ratingCounts[f.ID]++
				}
			}
		}
	}
	if err := cur.Err(); err != nil {
		return out, err
	}

	for k, sum := range ratingSums {
		if c := ratingCounts[k]; c > 0 {
			out.AvgRatings[k] = sum / float64(c)
		}
	}
	return out, nil
}

//
// ===== main =====
//

func main() {
	_ = godotenv.Overload(".env")

	port := getEnv("PORT", "8080")
	mongoURI := getEnv("MONGO_URI", "mongodb://localhost:27017")
	dbName := getEnv("DB_NAME", "dune_forms")

	log.Printf("MONGO_URI prefix: %s", func(s string) string {
		if len(mongoURI) > 18 {
			return mongoURI[:18]
		}
		return mongoURI
	}(mongoURI))

	// Mongo connect
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := mongo.Connect(ctx, options.Client().ApplyURI(mongoURI))
	if err != nil {
		log.Fatal(err)
	}
	db = client.Database(dbName)
	forms = db.Collection("forms")
	resps = db.Collection("responses")

	// Fiber app
	app := fiber.New()
	app.Use(cors.New(cors.Config{
		AllowOrigins: "*",
		AllowHeaders: "Origin, Content-Type, Accept",
	}))

	// Health
	app.Get("/health", func(c *fiber.Ctx) error {
		return c.JSON(fiber.Map{"ok": true})
	})

	api := app.Group("/api")

	// ----- Forms -----

	api.Post("/forms", func(c *fiber.Ctx) error {
		var payload Form
		if err := c.BodyParser(&payload); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err := validateFormPayload(&payload); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		now := time.Now()
		payload.CreatedAt = now
		payload.UpdatedAt = now

		res, err := forms.InsertOne(c.Context(), payload)
		if err != nil {
			return err
		}
		payload.ID = res.InsertedID.(primitive.ObjectID)
		return c.Status(fiber.StatusCreated).JSON(payload)
	})

	api.Get("/forms/:id", func(c *fiber.Ctx) error {
		id, err := primitive.ObjectIDFromHex(c.Params("id"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		var form Form
		if err := forms.FindOne(c.Context(), bson.M{"_id": id}).Decode(&form); err != nil {
			return fiber.ErrNotFound
		}
		return c.JSON(form)
	})

	api.Put("/forms/:id", func(c *fiber.Ctx) error {
		id, err := primitive.ObjectIDFromHex(c.Params("id"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		var payload Form
		if err := c.BodyParser(&payload); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err := validateFormPayload(&payload); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		payload.UpdatedAt = time.Now()

		_, err = forms.UpdateByID(c.Context(), id, bson.M{
			"$set": bson.M{
				"title":     payload.Title,
				"fields":    payload.Fields,
				"updatedAt": payload.UpdatedAt,
			},
		})
		if err != nil {
			return err
		}
		var updated Form
		if err := forms.FindOne(c.Context(), bson.M{"_id": id}).Decode(&updated); err != nil {
			return err
		}
		return c.JSON(updated)
	})

	// ----- Responses -----

	api.Post("/forms/:id/responses", func(c *fiber.Ctx) error {
		formID, err := primitive.ObjectIDFromHex(c.Params("id"))
		if err != nil {
			return fiber.ErrBadRequest
		}

		var form Form
		if err := forms.FindOne(c.Context(), bson.M{"_id": formID}).Decode(&form); err != nil {
			return fiber.ErrNotFound
		}

		var payload struct {
			Answers map[string]interface{} `json:"answers"`
		}
		if err := c.BodyParser(&payload); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}
		if err := validateAnswers(form.Fields, payload.Answers); err != nil {
			return fiber.NewError(fiber.StatusBadRequest, err.Error())
		}

		doc := Response{
			FormID:    formID,
			Answers:   payload.Answers,
			CreatedAt: time.Now(),
		}
		if _, err := resps.InsertOne(c.Context(), doc); err != nil {
			return err
		}
		return c.Status(fiber.StatusCreated).JSON(fiber.Map{"ok": true})
	})

	// ----- Analytics (snapshot) -----

	api.Get("/forms/:id/analytics", func(c *fiber.Ctx) error {
		id, err := primitive.ObjectIDFromHex(c.Params("id"))
		if err != nil {
			return fiber.ErrBadRequest
		}
		var form Form
		if err := forms.FindOne(c.Context(), bson.M{"_id": id}).Decode(&form); err != nil {
			return fiber.ErrNotFound
		}
		stats, err := computeAnalytics(c.Context(), form)
		if err != nil {
			return fiber.NewError(fiber.StatusInternalServerError, err.Error())
		}
		return c.JSON(stats)
	})

	log.Printf("listening on :%s", port)
	if err := app.Listen(":" + port); err != nil {
		log.Fatal(err)
	}
}
