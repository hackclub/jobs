package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
)

// webPage is served to anyone who visits over HTTP. It is intentionally plain
// HTML with no CSS.
const webPage = `<!DOCTYPE html>
<html>
<head>
<meta charset="utf-8">
<title>jobs.hackclub.com</title>
</head>
<body>
<p>to connect, open your terminal and run:</p>
<p><code>ssh -p 1337 jobs.hackclub.com</code></p>
</body>
</html>
`

func webHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprint(w, webPage)
}

// serveWeb serves the plain HTML page on HTTP_PORT (default 8080).
func serveWeb() {
	port := os.Getenv("HTTP_PORT")
	if port == "" {
		port = "8080"
	}
	fmt.Println("HTTP server running at 0.0.0.0:" + port)
	if err := http.ListenAndServe("0.0.0.0:"+port, http.HandlerFunc(webHandler)); err != nil {
		log.Println("http server stopped:", err)
	}
}
