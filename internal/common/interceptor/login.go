package interceptor

import (
	"net/http"

	"github.com/aqi/qlink-server/internal/common/enums"
	"github.com/aqi/qlink-server/internal/common/model"
	"github.com/aqi/qlink-server/internal/common/response"
	"github.com/aqi/qlink-server/internal/common/util"
	"github.com/gin-gonic/gin"
)

const loginUserKey = "loginUser"

// LoginInterceptor is a Gin middleware that validates JWT tokens.
// Compatible with Java's LoginInterceptor (ThreadLocal replacement via gin.Context).
func LoginInterceptor() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == "OPTIONS" {
			c.Status(204)
			c.Abort()
			return
		}
		// Only accept the token from the header; query-string tokens leak into
		// access logs, browser history and referrers.
		token := c.GetHeader("token")
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.BuildResult(enums.ACCOUNT_UNLOGIN))
			return
		}
		loginUser, err := util.ParseToken(token)
		if err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, response.BuildResult(enums.ACCOUNT_UNLOGIN))
			return
		}
		c.Set(loginUserKey, loginUser)
		c.Next()
	}
}

// GetLoginUser retrieves the LoginUser from gin.Context.
func GetLoginUser(c *gin.Context) *model.LoginUser {
	val, exists := c.Get(loginUserKey)
	if !exists {
		return nil
	}
	lu, ok := val.(*model.LoginUser)
	if !ok {
		return nil
	}
	return lu
}
