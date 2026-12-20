package api

import (
	"context"
	"errors"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/hakureiyuyuko/lmby/internal/auth"
	"github.com/hakureiyuyuko/lmby/internal/store"
)

type ctxKey int

const authCtxKey ctxKey = iota

// authContext 是挂在 request context 上的登录态。
type authContext struct {
	Session *store.Session
	User    *store.User
}

// currentAuth 取出登录态。只应在 requireAuth 保护的 handler 里调用。
func currentAuth(r *http.Request) *authContext {
	a, _ := r.Context().Value(authCtxKey).(*authContext)
	return a
}

// requireAuth 校验会话 Cookie，把登录态注入 context。
//
// 如果 context 里**已经**有登录态（比如外层中间件用管理密钥注入了「系统操作者」），
// 就直接放行 —— 那种请求本来就没有 cookie，再去要 cookie 就会把 bot 挡在门外。
func (s *Server) requireAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a := currentAuth(r); a != nil {
			next(w, r)
			return
		}
		token := readSessionCookie(r)
		if token == "" {
			writeError(w, http.StatusUnauthorized, "未登录")
			return
		}

		id := auth.HashSessionToken(token)
		sess, user, err := s.store.GetSessionUser(r.Context(), id)
		if err != nil {
			if !errors.Is(err, store.ErrNotFound) {
				s.log.Error("读取会话失败", "err", err)
			}
			clearSessionCookie(w, s.cfg.SecureCookies)
			writeError(w, http.StatusUnauthorized, "会话已失效，请重新登录")
			return
		}

		// 每 5 分钟才真正写一次库，避免每个请求都写 sessions 表。
		if err := s.store.TouchSessionIfStale(r.Context(), id, 5*time.Minute); err != nil {
			s.log.Warn("刷新会话活跃时间失败", "err", err)
		}

		ctx := context.WithValue(r.Context(), authCtxKey, &authContext{Session: sess, User: user})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// requireAdmin 在 requireAuth 之外再要求管理员身份（设置页、全局操作）。
//
// 非管理员返回 403 而不是 404：这是「你知道有这个东西但你没权限」的场景，
// 藏着反而让用户以为页面不存在、跑来问为什么打不开。
func (s *Server) requireAdmin(next http.HandlerFunc) http.Handler {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		a := currentAuth(r)
		if a == nil || a.User == nil || !a.User.IsAdmin {
			writeError(w, http.StatusForbidden, "只有管理员能改全站设置")
			return
		}
		next(w, r)
	})
}

// isAdmin 尝试从请求里解析会话（不产生 401），返回请求者是否管理员。
//
// 用于**公开**接口对管理员回更多信息（/healthz、/api/v1/meta）：
// 匿名调用只拿最少的存活状态，版本 / 路径 / 硬件列表只给管理员。
func (s *Server) isAdmin(r *http.Request) bool {
	if a := currentAuth(r); a != nil && a.User != nil {
		return a.User.IsAdmin
	}
	token := readSessionCookie(r)
	if token == "" {
		return false
	}
	_, u, err := s.store.GetSessionUser(r.Context(), auth.HashSessionToken(token))
	return err == nil && u != nil && u.IsAdmin
}

// statusRecorder 记录响应状态码与字节数，供访问日志使用。
type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (r *statusRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	n, err := r.ResponseWriter.Write(b)
	r.bytes += n
	return n, err
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// logRequests 输出访问日志（含耗时与状态码）。
func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		next.ServeHTTP(rec, r)

		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		level := s.log.Info
		if status >= 500 {
			level = s.log.Error
		}
		level("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
			"ip", clientIP(r),
		)
	})
}

// recoverPanic 兜住 panic，避免单个请求拖垮整个进程。
func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.log.Error("请求处理 panic",
					"err", rec,
					"path", r.URL.Path,
					"stack", string(debug.Stack()))
				writeError(w, http.StatusInternalServerError, "服务器内部错误")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// securityHeaders 设置一组通用安全响应头。
func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		// API 响应一律不缓存（含认证信息与元数据），防止中间代理缓存。
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}
