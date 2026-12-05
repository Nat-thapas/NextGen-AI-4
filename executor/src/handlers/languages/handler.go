// Package languages lists the languages the executor runs and their versions:
//
//	GET /languages         every language
//	GET /languages/:name   one language
package languages

import (
	"github.com/gofiber/fiber/v3"

	"nextgen-ai-executor/executor/src/utils/response"
)

// Language is a language and the versions a request may ask for.
type Language struct {
	Name     string   `json:"name"`
	Versions []string `json:"versions"`
}

func Register(app *fiber.App, languages []Language) {
	app.Get("/languages", func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{"languages": languages})
	})
	app.Get("/languages/:name", func(c fiber.Ctx) error {
		name := c.Params("name")
		for _, l := range languages {
			if l.Name == name {
				return c.JSON(l)
			}
		}
		return response.Error(c, fiber.StatusNotFound, "unknown language")
	})
}
