package response

import "github.com/gofiber/fiber/v3"

// Error writes an error body with the same shape as validation errors:
// {"errors": [message], "properties": {}}. extra fields are added to the body.
func Error(c fiber.Ctx, status int, message string, extra ...fiber.Map) error {
	body := fiber.Map{
		"errors":     []string{message},
		"properties": fiber.Map{},
	}
	for _, m := range extra {
		for k, v := range m {
			body[k] = v
		}
	}
	return c.Status(status).JSON(body)
}
