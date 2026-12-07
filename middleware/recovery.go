package middleware

import (
	"errors"
	"fmt"
	"net/http"
	"runtime/debug"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/logger"
)

// Recovery catches a crash in a handler, logs it with details, and replies with a generic error if nothing was sent yet.
func Recovery(l *zap.Logger) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			recovered := recover()
			if recovered == nil {
				return
			}
			if err, ok := recovered.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(recovered)
			}
			l.Error(
				"panic recovered",
				zap.String("panic", fmt.Sprint(recovered)),
				zap.ByteString("stack", debug.Stack()),
				zap.String("method", c.Request.Method),
				zap.String("route", routeOf(c)),
				logger.RequestIDField(logger.RequestIDFromContext(c.Request.Context())),
			)
			if c.Writer.Written() {
				c.Abort()
				return
			}
			httperror.Write(c, httperror.Internal("internal error"))
		}()
		c.Next()
	}
}
