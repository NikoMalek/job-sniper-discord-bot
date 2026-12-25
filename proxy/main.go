package main

import (
	"log"
	"net/http"
	"os"

	handler "jobsniper-proxy/api"
)

func main() {
	if os.Getenv("PROXY_SECRET") == "" {
		log.Fatal("PROXY_SECRET es obligatorio")
	}
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8081"
	}
	http.HandleFunc("/", handler.Handler)
	log.Printf("proxy escuchando en %s", addr)
	log.Fatal(http.ListenAndServe(addr, nil))
}
