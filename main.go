package main

import (
	"embed"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed template.html
var tmplFS embed.FS

type FileInfo struct {
	Name           string
	Path           string
	IsDir          bool
	IsVideo        bool
	IsImage        bool
	Size           int64
	NeedsTranscode bool
}

var rootDir string
var hasFFmpeg bool

func init() {
	// Check if ffmpeg is available
	_, err := exec.LookPath("ffmpeg")
	hasFFmpeg = err == nil
	if hasFFmpeg {
		log.Println("✅ FFmpeg found - MKV transcoding enabled for iOS devices")
	} else {
		log.Println("⚠️  FFmpeg not found - MKV files won't play on iOS devices")
		log.Println("   Install ffmpeg to enable transcoding: https://ffmpeg.org/download.html")
	}
}

func main() {
	if len(os.Args) < 2 {
		log.Fatal("Usage: go run main.go <directory_to_serve>")
	}

	rootDir = os.Args[1]

	// Validate directory exists
	if _, err := os.Stat(rootDir); os.IsNotExist(err) {
		log.Fatalf("Directory does not exist: %s", rootDir)
	}

	// Create template with custom function
	tmpl := template.Must(template.New("template.html").Funcs(template.FuncMap{
		"formatSize": formatSize,
	}).ParseFS(tmplFS, "template.html"))

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		handleBrowse(w, r, tmpl)
	})

	http.HandleFunc("/media/", func(w http.ResponseWriter, r *http.Request) {
		handleMedia(w, r)
	})

	port := ":8080"
	fmt.Println("✅ Server started successfully!")
	fmt.Printf("🌐 Local: http://localhost%s\n", port)

	// Print network IPs
	addrs, err := net.InterfaceAddrs()
	if err == nil {
		for _, addr := range addrs {
			if ipnet, ok := addr.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
				if ipnet.IP.To4() != nil {
					fmt.Printf("📱 Network: http://%s%s\n", ipnet.IP.String(), port)
				}
			}
		}
	}

	log.Fatal(http.ListenAndServe(port, nil))
}

func handleBrowse(w http.ResponseWriter, r *http.Request, tmpl *template.Template) {
	reqPath := r.URL.Query().Get("path")

	// Security: prevent directory traversal
	reqPath = filepath.Clean(reqPath)
	if strings.Contains(reqPath, "..") {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	absPath := filepath.Join(rootDir, reqPath)

	entries, err := os.ReadDir(absPath)
	if err != nil {
		http.Error(w, "Cannot read directory", http.StatusInternalServerError)
		return
	}

	files := []FileInfo{}
	for _, e := range entries {
		fullPath := filepath.Join(reqPath, e.Name())
		info := FileInfo{
			Name:  e.Name(),
			Path:  fullPath,
			IsDir: e.IsDir(),
		}

		if !e.IsDir() {
			l := strings.ToLower(e.Name())
			if strings.HasSuffix(l, ".mp4") || strings.HasSuffix(l, ".mkv") ||
				strings.HasSuffix(l, ".webm") || strings.HasSuffix(l, ".avi") ||
				strings.HasSuffix(l, ".mov") {
				info.IsVideo = true
				// MKV files need transcoding for iOS
				if strings.HasSuffix(l, ".mkv") {
					info.NeedsTranscode = true
				}
			} else if strings.HasSuffix(l, ".jpg") || strings.HasSuffix(l, ".png") ||
				strings.HasSuffix(l, ".jpeg") || strings.HasSuffix(l, ".gif") ||
				strings.HasSuffix(l, ".webp") {
				info.IsImage = true
			}

			// Get file size
			if fileInfo, err := e.Info(); err == nil {
				info.Size = fileInfo.Size()
			}
		}
		files = append(files, info)
	}

	data := struct {
		Files     []FileInfo
		Current   string
		Parent    string
		HasFFmpeg bool
	}{
		Files:     files,
		Current:   reqPath,
		Parent:    filepath.Dir(reqPath),
		HasFFmpeg: hasFFmpeg,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	tmpl.Execute(w, data)
}

func handleMedia(w http.ResponseWriter, r *http.Request) {
	// Remove /media/ prefix
	mediaPath := strings.TrimPrefix(r.URL.Path, "/media/")

	// Security: prevent directory traversal
	mediaPath = filepath.Clean(mediaPath)
	if strings.Contains(mediaPath, "..") {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	fullPath := filepath.Join(rootDir, mediaPath)

	// Log request for debugging
	logRequest(r, fullPath)

	ext := strings.ToLower(filepath.Ext(fullPath))
	userAgent := r.Header.Get("User-Agent")
	isIOS := strings.Contains(userAgent, "iPhone") || strings.Contains(userAgent, "iPad")
	rangeHeader := r.Header.Get("Range")
	shouldTranscode := r.URL.Query().Get("transcode") == "1"

	// If it's an MKV file and user is on iOS with transcode flag
	if ext == ".mkv" && isIOS && shouldTranscode {
		if !hasFFmpeg {
			http.Error(w, "MKV files are not supported on iOS. Install ffmpeg on the server for transcoding support.", http.StatusNotImplemented)
			return
		}

		// Safari makes probe requests - respond without transcoding
		if rangeHeader != "" {
			// Parse to see if it's a tiny probe
			if strings.HasPrefix(rangeHeader, "bytes=0-") {
				rangeSpec := strings.TrimPrefix(rangeHeader, "bytes=0-")
				if end, err := strconv.ParseInt(rangeSpec, 10, 64); err == nil && end < 2000 {
					// It's a probe - just return dummy data
					log.Printf("📡 Safari probe request detected, returning dummy response")
					w.Header().Set("Content-Type", "video/mp4")
					w.Header().Set("Accept-Ranges", "none")
					w.Header().Set("Content-Length", strconv.FormatInt(end+1, 10))
					w.WriteHeader(http.StatusOK)
					w.Write(make([]byte, end+1))
					return
				}
			}
		}

		// Full request - start transcoding
		log.Printf("🎬 Starting full transcode for iOS")
		handleTranscode(w, r, fullPath)
		return
	}

	// Standard file serving for non-MKV or non-iOS
	file, err := os.Open(fullPath)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		http.Error(w, "Cannot stat file", http.StatusInternalServerError)
		return
	}

	size := stat.Size()
	contentType := getContentType(ext)

	log.Printf("Serving: %s (size: %d bytes, type: %s)", filepath.Base(fullPath), size, contentType)

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "no-cache")

	if rangeHeader == "" {
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		io.Copy(w, file)
		return
	}

	rangeHeader = strings.TrimSpace(rangeHeader)
	if !strings.HasPrefix(rangeHeader, "bytes=") {
		http.Error(w, "Invalid range format", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	rangeSpec := strings.TrimPrefix(rangeHeader, "bytes=")
	parts := strings.Split(rangeSpec, "-")

	if len(parts) != 2 {
		http.Error(w, "Invalid range specification", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	var start, end int64

	if parts[0] != "" {
		start, err = strconv.ParseInt(parts[0], 10, 64)
		if err != nil || start < 0 || start >= size {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			http.Error(w, "Invalid range start", http.StatusRequestedRangeNotSatisfiable)
			return
		}
	}

	if parts[1] != "" {
		end, err = strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start || end >= size {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			http.Error(w, "Invalid range end", http.StatusRequestedRangeNotSatisfiable)
			return
		}
	} else {
		end = size - 1
	}

	log.Printf("Range request: %d-%d/%d", start, end, size)

	if _, err := file.Seek(start, 0); err != nil {
		http.Error(w, "Seek failed", http.StatusInternalServerError)
		return
	}

	contentLength := end - start + 1
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
	w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	w.WriteHeader(http.StatusPartialContent)

	buffer := make([]byte, 32*1024)
	remaining := contentLength

	for remaining > 0 {
		toRead := int64(len(buffer))
		if toRead > remaining {
			toRead = remaining
		}

		n, err := file.Read(buffer[:toRead])
		if err != nil && err != io.EOF {
			return
		}
		if n == 0 {
			break
		}

		if _, err := w.Write(buffer[:n]); err != nil {
			return
		}

		remaining -= int64(n)

		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
}

func handleTranscode(w http.ResponseWriter, r *http.Request, fullPath string) {
	log.Printf("🔄 Transcoding MKV to MP4: %s", filepath.Base(fullPath))

	// Set headers for streaming (no ranges supported)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	// Don't set Content-Length since we don't know the transcoded size
	// This forces Safari to use progressive download

	// FFmpeg command - use libx264 for guaranteed iOS compatibility
	// Use ultrafast preset to start streaming quickly
	cmd := exec.Command("ffmpeg",
		"-i", fullPath,
		"-c:v", "libx264", // Encode to H.264 (slower but works)
		"-preset", "ultrafast", // Fast encoding
		"-crf", "23", // Good quality
		"-c:a", "aac", // AAC audio
		"-b:a", "128k", // Audio bitrate
		"-movflags", "frag_keyframe+empty_moov+default_base_moof", // Progressive streaming
		"-f", "mp4",
		"-loglevel", "error", // Only show errors
		"pipe:1", // Output to stdout
	)

	// Capture stderr for debugging
	stderr, _ := cmd.StderrPipe()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("Error creating pipe: %v", err)
		http.Error(w, "Transcoding setup failed", http.StatusInternalServerError)
		return
	}

	if err := cmd.Start(); err != nil {
		log.Printf("Error starting ffmpeg: %v", err)
		http.Error(w, "Transcoding failed to start", http.StatusInternalServerError)
		return
	}

	// Log any errors from ffmpeg in background
	go func() {
		buf := make([]byte, 1024)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				log.Printf("FFmpeg: %s", string(buf[:n]))
			}
			if err != nil {
				break
			}
		}
	}()

	// Write header to start response
	w.WriteHeader(http.StatusOK)

	// Stream the output with flushing
	buffer := make([]byte, 64*1024) // 64KB chunks
	written := int64(0)

	for {
		n, err := stdout.Read(buffer)
		if n > 0 {
			if _, writeErr := w.Write(buffer[:n]); writeErr != nil {
				log.Printf("Client disconnected during transcode")
				cmd.Process.Kill()
				return
			}
			written += int64(n)

			// Flush regularly for smooth playback
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("Error reading transcode output: %v", err)
			break
		}
	}

	cmd.Wait()
	log.Printf("✅ Transcoded and streamed %d bytes", written)
}

func getContentType(ext string) string {
	types := map[string]string{
		".mp4":  "video/mp4",
		".m4v":  "video/mp4",
		".mkv":  "video/x-matroska",
		".webm": "video/webm",
		".avi":  "video/x-msvideo",
		".mov":  "video/quicktime",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".png":  "image/png",
		".gif":  "image/gif",
		".webp": "image/webp",
	}

	if ct, ok := types[ext]; ok {
		return ct
	}
	return "application/octet-stream"
}

func logRequest(r *http.Request, message string) {
	userAgent := r.Header.Get("User-Agent")
	rangeHeader := r.Header.Get("Range")
	log.Printf("[%s] %s | UA: %s | Range: %s", r.Method, message, userAgent, rangeHeader)
}

func formatSize(bytes int64) string {
	if bytes == 0 {
		return "0 B"
	}
	const unit = 1024
	if bytes < unit {
		return fmt.Sprintf("%d B", bytes)
	}
	div, exp := int64(unit), 0
	for n := bytes / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	sizes := []string{"KB", "MB", "GB", "TB"}
	return fmt.Sprintf("%.1f %s", float64(bytes)/float64(div), sizes[exp])
}
