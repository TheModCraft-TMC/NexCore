-- ─────────────────────────────────────────────────────────────────────────────
-- nexcore ssr_cache.lua
-- Runs as body_filter_by_lua_file inside the @framework location.
-- Accumulates the proxied response body and writes it to disk on the final
-- chunk so NGINX can serve it statically on all future requests.
--
-- Tokens replaced by server.js before writing to /etc/nginx/:
--   __CACHE_DIR__  →  /usr/share/nginx/html/__ssr_cache__
-- ─────────────────────────────────────────────────────────────────────────────

local status  = ngx.status
local ct      = ngx.header["Content-Type"] or ""
local encoding = ngx.header["Content-Encoding"]
local uri     = ngx.var.uri
local args    = ngx.var.args or ""

-- Cached files are served as plain HTML without the upstream Content-Encoding.
-- Skip encoded responses even if a framework ignores the identity request.
if not (
    ct:find("text/html")  ~= nil  and
    (encoding == nil or (type(encoding) == "string" and encoding:lower() == "identity")) and
    status >= 200         and
    status <  300         and
    uri:sub(1, 5)         ~= "/api/"  and
    args                  == ""
) then
    return
end

-- Accumulate body chunks across filter invocations
local chunk   = ngx.arg[1]
local is_last = ngx.arg[2]

if chunk and chunk ~= "" then
    local buf    = ngx.ctx.ssr_buf or {}
    buf[#buf+1]  = chunk
    ngx.ctx.ssr_buf = buf
end

-- Write to disk on the final chunk
if is_last and ngx.ctx.ssr_buf then
    local body    = table.concat(ngx.ctx.ssr_buf)

    -- Normalise URI → cache path
    --   /          →  __CACHE_DIR__/index/index.html
    --   /about     →  __CACHE_DIR__/about/index.html
    --   /blog/post →  __CACHE_DIR__/blog/post/index.html
    local clean   = uri:gsub("/+$", "")
    if clean == "" then clean = "/index" end
    local outfile = "__CACHE_DIR__" .. clean .. "/index.html"
    local dir     = outfile:match("^(.+)/[^/]+$")

    os.execute("mkdir -p '" .. dir .. "'")

    local f = io.open(outfile, "w")
    if f then
        f:write(body)
        f:close()
    end
end
