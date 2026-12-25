"""Says what it received, or redirects to an address that functions must not reach."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        redirect = self.path == "/redirect"
        self.send_response(302 if redirect else 200)
        if redirect:
            self.send_header("Location", "http://169.254.169.254/")
        body = f"INTERNAL depth={self.headers.get('Baseveo-Function-Depth')} key={len(self.headers.get('Baseveo-Functions-Key') or '')}".encode()
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


ThreadingHTTPServer(("", 7000), Handler).serve_forever()
