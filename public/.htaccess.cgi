# TypeDock .htaccess - Standard CGI deployment (Apache + mod_cgi / mod_cgid)
# Rename this file to .htaccess and rename/symlink app.fcgi to app.cgi.
# Works at domain root or any subdirectory (e.g. https://example.com/blog/)

Options +ExecCGI -Indexes
AddHandler cgi-script .cgi

<IfModule mod_rewrite.c>
    RewriteEngine On

    # Preserve Authorization header across CGI rewrites (needed for REST API Bearer keys)
    RewriteCond %{HTTP:Authorization} ^(.*)
    RewriteRule .* - [E=HTTP_AUTHORIZATION:%1]

    # Block direct web access to runtime data, backups, config, and hidden dotfiles
    RewriteRule ^(storage|config\.json|\.secrets\.json|\.git)(/|$) - [F,L]

    # Never rewrite app.cgi onto itself
    RewriteRule ^app\.cgi(/.*)?$ - [L]

    # Serve ONLY public static assets directly from Apache for maximum speed
    RewriteCond %{REQUEST_URI} /(admin/(dist|assets)|uploads|themes/[^/]+/assets)/
    RewriteCond %{REQUEST_FILENAME} -f
    RewriteRule ^ - [L]

    # Route everything else (/, /posts/..., /admin/..., /plugins/..., /sources/..., /api/v1/...) to app.cgi
    RewriteRule ^(.*)$ app.cgi/$1 [QSA,L]
</IfModule>

<FilesMatch "^(\.env.*|\..*|config\.json|.*\.(sql|db|db-wal|db-shm|sqlite|sh|log|ini|bak|swp|prev))$">
    <IfModule mod_authz_core.c>
        Require all denied
    </IfModule>
    <IfModule !mod_authz_core.c>
        Order allow,deny
        Deny from all
    </IfModule>
</FilesMatch>
