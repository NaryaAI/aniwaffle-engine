// Aniwaffle Engine answers the VOICEVOX engine HTTP API and speaks with Aniwaffle voices.
// It is an independent program, not made or approved by the VOICEVOX project.
package main

import (
	"flag"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// browserCommand gives the command that opens a page. On Linux the helper can become the browser itself,
// so a shell starts it in the background and exits.
func browserCommand(system, url string) (name string, args []string) {
	switch system {
	case "windows":
		return "rundll32", []string{"url.dll,FileProtocolHandler", url}
	case "darwin":
		return "open", []string{url}
	}
	return "sh", []string{"-c", `command -v xdg-open >/dev/null && { xdg-open "$1" & }`, "sh", url}
}

// openBrowser starts the browser so that it outlives the engine. The editor stops an engine by killing
// it and all its descendants. On Windows and macOS the helper hands the page over and exits at once.
func openBrowser(url string) {
	name, args := browserCommand(runtime.GOOS, url)
	cmd := exec.Command(name, args...)
	cmd.Dir, _ = os.UserHomeDir() // not the engine's own folder, which the editor must be able to replace
	cmd.SysProcAttr = ownSession
	go func() {
		if err := cmd.Run(); err != nil {
			log.Print("open this page in a browser: ", url)
		}
	}()
}

const defaultPort = 50062 // also in engine_manifest.json and page.html

func main() {
	host := flag.String("host", "127.0.0.1", "address to listen on")
	port := flag.Int("port", defaultPort, "port to listen on")
	origins := flag.String("allow-origin", "", "web origins that may call the engine, separated by commas")
	noBrowser := flag.Bool("no-browser", false, "never open the settings page by itself")
	trace := flag.Bool("trace", false, "log each request's path")
	flag.Bool("use_gpu", false, "accepted and ignored, the editor can send it")
	flag.Parse()
	log.SetFlags(log.Ltime)
	log.SetOutput(os.Stdout) // the editor marks everything on stderr as an error

	configDir, err := os.UserConfigDir()
	if err != nil {
		log.Fatal(err)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		log.Fatal(err)
	}
	s, err := newServer("https://aniwaffle.com", filepath.Join(configDir, "aniwaffle-engine"),
		filepath.Join(cacheDir, "aniwaffle-engine"), os.Getenv("ANIWAFFLE_API_KEY"))
	if err != nil {
		log.Fatal("The engine stops: ", err)
	}
	s.trace, s.host = *trace, *host
	for origin := range strings.SplitSeq(*origins, ",") {
		if origin = strings.TrimSpace(origin); origin != "" {
			s.origins = append(s.origins, origin)
		}
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
	if err != nil {
		log.Fatal(err)
	}
	local := *host
	if ip := net.ParseIP(local); ip != nil && ip.IsUnspecified() {
		local = "127.0.0.1"
	}
	address := "http://" + net.JoinHostPort(local, strconv.Itoa(*port))
	log.Print("Aniwaffle Engine ", version, " is ready at ", address)
	if !*noBrowser {
		s.browse = func() { openBrowser(address) }
		welcome := sync.OnceFunc(s.welcome)
		if os.Getenv("VV_OUTPUT_LOG_UTF8") != "" { // set by the editor
			s.moved = *port != defaultPort
			// The editor's window is not up yet and would hide the page, so wait until it loads the voices.
			s.onSpeakers = func() { time.AfterFunc(4*time.Second, welcome) }
		} else {
			welcome()
		}
	}
	log.Fatal(s.serve(listener))
}
