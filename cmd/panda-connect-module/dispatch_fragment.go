package main

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/skaronator/panda-connect/internal/x1cdispatch"
)

// dispatchFragment extends the camera OpenAPI document without changing the
// camera contract. The host mounts both paths under the module namespace.
func dispatchFragment(camera []byte) ([]byte, error) {
	var document map[string]any
	if err := json.Unmarshal(camera, &document); err != nil {
		return nil, fmt.Errorf("read camera OpenAPI: %w", err)
	}
	paths, ok := document["paths"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("camera OpenAPI has no paths object")
	}
	paths["/dispatch/{device}/review"] = dispatchReviewPath()
	paths["/dispatch/{device}/start"] = dispatchStartPath()
	paths["/jobs/{device}/thumbnail"] = thumbnailPath()
	paths[platesRoute] = platesPath()
	components, _ := document["components"].(map[string]any)
	if components == nil {
		components = make(map[string]any)
	}
	components["schemas"] = dispatchSchemas()
	document["components"] = components
	return json.Marshal(document)
}

func dispatchReviewPath() map[string]any {
	return map[string]any{"post": map[string]any{
		"operationId": "reviewPandaConnectDispatch",
		"summary":     "Review a single X1 Carbon print",
		"description": "Review the exact single-plate archive before an explicit start.",
		"parameters": []any{map[string]any{
			"name": "device", "in": "path", "required": true, "description": "Device id.",
			"schema": map[string]any{"type": "string", "format": "uuid"},
		}},
		"requestBody": dispatchRequestBody(map[string]any{
			"type": "object", "properties": map[string]any{
				"path": map[string]any{"type": "string", "pattern": `^/sdcard/[A-Za-z0-9][A-Za-z0-9 ._()\-]*\.gcode\.3mf$`},
			}, "required": []string{"path"}, "additionalProperties": false,
		}),
		"responses": dispatchResponses(map[string]any{
			"$ref": "#/components/schemas/Review",
		}),
	}}
}

func dispatchStartPath() map[string]any {
	selection := map[string]any{"type": "object", "properties": map[string]any{
		"id":     map[string]any{"type": "integer", "minimum": 1, "maximum": 8},
		"source": map[string]any{"type": "string", "pattern": `^(A[1-4]|B[1-4]|external)$`},
	}, "required": []string{"id", "source"}, "additionalProperties": false}
	boolean := map[string]any{"type": "boolean"}
	options := map[string]any{"type": "object", "properties": map[string]any{
		"timelapse": boolean, "bed_leveling": boolean, "flow_calibration": boolean,
	}, "required": []string{"timelapse", "bed_leveling", "flow_calibration"}, "additionalProperties": false}
	return map[string]any{"post": map[string]any{
		"operationId": "startPandaConnectDispatch",
		"summary":     "Start a reviewed X1 Carbon print",
		"description": "Start only after checking the review, clearing the bed and confirming the exact mapping.",
		"parameters": []any{map[string]any{
			"name": "device", "in": "path", "required": true, "description": "Device id.",
			"schema": map[string]any{"type": "string", "format": "uuid"},
		}},
		"requestBody": dispatchRequestBody(map[string]any{
			"type": "object", "properties": map[string]any{
				"token":      map[string]any{"type": "string", "pattern": `^[0-9a-f]{32}$`},
				"sha256":     map[string]any{"type": "string", "pattern": `^[0-9a-f]{64}$`},
				"plate":      map[string]any{"type": "integer", "minimum": 1},
				"selections": map[string]any{"type": "array", "minItems": 1, "maxItems": 8, "items": selection},
				"options":    options,
				"confirm":    map[string]any{"type": "string", "const": "start"},
			}, "required": []string{"token", "sha256", "plate", "selections", "options", "confirm"},
			"additionalProperties": false,
		}),
		"responses": dispatchResponses(map[string]any{
			"$ref": "#/components/schemas/Result",
		}),
	}}
}

func dispatchSchemas() map[string]any {
	filament := map[string]any{"type": "object", "properties": map[string]any{
		"id": map[string]any{"type": "integer", "minimum": 1}, "material": map[string]any{"type": "string"},
		"color": map[string]any{"type": "string", "pattern": `^#[0-9A-Fa-f]{6}$`},
	}, "required": []string{"id", "material", "color"}, "additionalProperties": false}
	source := map[string]any{"type": "object", "properties": map[string]any{
		"label": map[string]any{"type": "string"}, "material": map[string]any{"type": "string"},
		"color": map[string]any{"type": "string", "pattern": `^#[0-9A-Fa-f]{6}$`},
	}, "required": []string{"label", "material", "color"}, "additionalProperties": false}
	slice := map[string]any{"type": "object", "properties": map[string]any{
		"plate": map[string]any{"type": "integer", "minimum": 1}, "model": map[string]any{"type": "string"},
		"nozzle": map[string]any{"type": "string"}, "filaments": map[string]any{"type": "array", "items": filament},
		"bed_type": map[string]any{
			"type": "string", "enum": x1cdispatch.BedTypes,
			"description": "The plate type the reviewed plate was sliced for, according to its slicer metadata. Omitted if " +
				"unknown. Information only: it is not a start option and does not detect the plate in the printer.",
		},
	}, "required": []string{"plate", "model", "nozzle", "filaments"}, "additionalProperties": false}
	return map[string]any{
		"Thumbnail": thumbnailSchema(),
		"Plates":    platesSchema(),
		"Review": map[string]any{"type": "object", "properties": map[string]any{
			"token": map[string]any{"type": "string", "pattern": `^[0-9a-f]{32}$`},
			"path":  map[string]any{"type": "string"}, "sha256": map[string]any{"type": "string", "pattern": `^[0-9a-f]{64}$`},
			"size": map[string]any{"type": "integer", "minimum": 0}, "slice": slice,
			"sources": map[string]any{"type": "array", "items": source}, "thumbnail_png": thumbnailPNGSchema(),
		}, "required": []string{"token", "path", "sha256", "size", "slice", "sources"}, "additionalProperties": false},
		"Result": map[string]any{"type": "object", "properties": map[string]any{
			"job_id": map[string]any{"type": "string"},
		}, "required": []string{"job_id"}, "additionalProperties": false},
	}
}

func dispatchRequestBody(schema map[string]any) map[string]any {
	return map[string]any{"required": true, "content": map[string]any{
		"application/json": map[string]any{"schema": schema},
	}}
}

func dispatchResponses(success map[string]any) map[string]any {
	return map[string]any{
		"200": map[string]any{"description": "The request succeeded.", "content": map[string]any{
			"application/json": map[string]any{"schema": success},
		}},
		"400":                            map[string]any{"description": "Malformed JSON or request."},
		"403":                            map[string]any{"description": "The caller may not operate the printer."},
		"409":                            map[string]any{"description": "The printer or review is unsafe, stale or unavailable. Do not retry automatically."},
		"503":                            map[string]any{"description": "The result is ambiguous or was not confirmed. Never retry automatically."},
		"405":                            map[string]any{"description": "Only authenticated POST is supported."},
		strconv.Itoa(httpStatusNotFound): map[string]any{"description": "No such dispatch route."},
	}
}

const httpStatusNotFound = 404
