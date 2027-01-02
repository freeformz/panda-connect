package main

import (
	"encoding/base64"

	"github.com/skaronator/panda-connect/internal/x1cpreview"
)

func thumbnailPNGSchema() map[string]any {
	return map[string]any{"type": "string", "contentEncoding": "base64", "contentMediaType": "image/png",
		"maxLength":   base64.StdEncoding.EncodedLen(x1cpreview.ThumbnailMaxBytes),
		"description": "The reviewed plate as a newly encoded PNG, at most 120 pixels per side. Omitted if none was made.",
	}
}

func thumbnailSchema() map[string]any {
	return map[string]any{"oneOf": []any{
		map[string]any{"type": "object", "maxProperties": 0},
		map[string]any{"type": "object", "properties": map[string]any{
			"job_id":        map[string]any{"type": "string", "format": "uuid", "description": "Connect's job id."},
			"device_job_id": map[string]any{"type": "string", "description": "The printer's job id."},
			"current":       map[string]any{"type": "boolean"},
			"thumbnail_png": thumbnailPNGSchema(),
		}, "required": []string{"job_id", "device_job_id", "current", "thumbnail_png"}, "additionalProperties": false},
	}}
}

func thumbnailPath() map[string]any {
	return map[string]any{"get": map[string]any{
		"operationId": "getPandaConnectJobThumbnail",
		"summary":     "Show the plate of a print you started",
		"description": "For the signed-in user who started it and may still operate the printer. Answers the current job, " +
			"or the last one while there is none. Any other case is an empty object. Requires Accept: application/json, " +
			"with no query or body.",
		"parameters": []any{map[string]any{
			"name": "device", "in": "path", "required": true, "description": "Device id.",
			"schema": map[string]any{"type": "string", "format": "uuid"},
		}},
		"responses": map[string]any{
			"200": map[string]any{"description": "The image, or an empty object.", "content": map[string]any{
				"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Thumbnail"}},
			}},
			"400": map[string]any{"description": "Malformed request."},
			"403": map[string]any{"description": "The caller may not operate the printer."},
			"404": map[string]any{"description": "No such route."},
			"409": map[string]any{"description": "Busy, or the host could not read the printer."},
			"503": map[string]any{"description": "The lookup is unavailable."},
		},
	}}
}

func platesSchema() map[string]any {
	png := thumbnailPNGSchema()
	png["description"] = "The reviewed plate as a newly encoded PNG, at most 120 pixels per side."
	plate := map[string]any{"type": "object", "properties": map[string]any{
		"job_id":        map[string]any{"type": "string", "format": "uuid", "description": "Connect's job id."},
		"thumbnail_png": png,
	}, "required": []string{"job_id", "thumbnail_png"}, "additionalProperties": false}
	return map[string]any{"type": "object", "properties": map[string]any{
		"plates": map[string]any{"type": "array", "maxItems": platesLimit, "items": plate},
	}, "required": []string{"plates"}, "additionalProperties": false}
}

func platesPath() map[string]any {
	return map[string]any{"get": map[string]any{
		"operationId": "pandaJobPlates",
		"summary":     "Show the plates of your recent prints",
		"description": "The reviewed plates of up to 8 recently confirmed prints that the signed-in user started, newest " +
			"first, for printers they may still operate. Requires Accept: application/json, with no query or body.",
		"responses": map[string]any{
			"200": map[string]any{"description": "The plates, or an empty list.", "content": map[string]any{
				"application/json": map[string]any{"schema": map[string]any{"$ref": "#/components/schemas/Plates"}},
			}},
			"400": map[string]any{"description": "Malformed request."},
			"403": map[string]any{"description": "The caller is not a user."},
			"409": map[string]any{"description": "Busy."},
			"503": map[string]any{"description": "The lookup is unavailable or took too long."},
		},
	}}
}
