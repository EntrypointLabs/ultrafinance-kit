// Package apidocs serves a service's OpenAPI spec and a browsable reference page with its assets embedded in the binary.
package apidocs

import (
	"embed"
	"fmt"
	"html"
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/EntrypointLabs/ultrafinance-kit/brand"
)

const (
	scalarScript = "scalar-api-reference-1.62.4.js"
	scriptPath   = "/docs/assets/" + scalarScript
	specPath     = "/docs/openapi.json"
	faviconPath  = "/docs/favicon.svg"
	pageFormat   = `<!doctype html>
<html lang="en">
  <head>
    <meta charset="utf-8">
    <meta name="viewport" content="width=device-width, initial-scale=1">
    <title>%s</title>
    <link rel="icon" href="%s" type="image/svg+xml">
  </head>
  <body>
    <div id="app"></div>
    <script src="%s"></script>
    <script>
      Scalar.createApiReference('#app', { url: '%s', theme: 'purple' });
    </script>
  </body>
</html>
`
)

//go:embed assets
var assets embed.FS

// Register serves the Scalar API reference at /docs, the raw spec at /docs/openapi.json and the UltraFinance favicon at /docs/favicon.svg.
func Register(r gin.IRouter, title, spec string, handlers ...gin.HandlerFunc) {
	page := []byte(fmt.Sprintf(pageFormat, html.EscapeString(title), faviconPath, scriptPath, specPath))
	body := []byte(spec)

	docs := r.Group("/docs", handlers...)
	uncached := docs.Group("", cacheControl("no-store"))
	uncached.GET("", serveBytes("text/html; charset=utf-8", page))
	uncached.GET("/", serveBytes("text/html; charset=utf-8", page))
	uncached.GET("/openapi.json", serveBytes("application/json; charset=utf-8", body))
	docs.GET("/favicon.svg", cacheControl("public, max-age=3600"), serveBytes("image/svg+xml", []byte(brand.FaviconSVG())))
	docs.Group("/assets", cacheControl("public, max-age=3600")).
		StaticFileFS("/"+scalarScript, "assets/"+scalarScript, http.FS(assets))
}

// cacheControl sets the Cache-Control header to the given value before the next handler runs.
func cacheControl(value string) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", value)
		c.Next()
	}
}

// serveBytes replies with the given content type and body.
func serveBytes(contentType string, body []byte) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Data(http.StatusOK, contentType, body)
	}
}
