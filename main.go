package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/gin-gonic/gin"
)

const (
	cameraCount = 3
)

// CalibrationServerState holds the configuration and state for the calibration server.
type CalibrationServerState struct {
	pubsubClient *pubsub.Client
	timestampCh  chan int64
}

// getEnv is a helper to read an environment variable or return a fallback.
func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

var mjpegServiceURL string

func main() {
	log.Println("Starting stateful calibration server")

	projectID := getEnv("GCP_PROJECT_ID", "binocular-cv")
	subscriptionID := getEnv("SUBSCRIPTION_ID", "calibration-server-subscription")

	mjpegServiceURL = getEnv("MJPEG_SERVICE_URL", "http://mjpeg:80")

	ctx := context.Background()
	client, err := pubsub.NewClient(ctx, projectID)
	if err != nil {
		log.Fatalf("Failed to create Pub/Sub client: %v", err)
	}
	defer client.Close()

	// Create a buffered channel to accumulate timestamps.
	timestampCh := make(chan int64, 10000)

	state := &CalibrationServerState{
		pubsubClient: client,
		timestampCh:  timestampCh,
	}

	// Start the Pub/Sub message receiver in a background goroutine.
	go func() {
		subscription := client.Subscription(subscriptionID)
		log.Printf("Listening for messages on subscription: %s", subscriptionID)
		err := subscription.Receive(ctx, func(ctx context.Context, message *pubsub.Message) {
			processMessage(ctx, state.timestampCh, message)
		})
		if err != nil {
			log.Fatalf("Error receiving messages from Pub/Sub: %v", err)
		}
	}()

	// Set up the HTTP server.
	router := gin.Default()
	router.Use(func(c *gin.Context) {
		log.Printf("Incoming request: Method=%s, Path=%s", c.Request.Method, c.Request.URL.Path)
		c.Next()
	})

	router.GET("/health", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	})

	router.POST("/calibrate", state.handleCalibrate)
	router.GET("/status", state.handleStatus)
	router.GET("/timestamps", state.handleGetTimestamps)

	log.Println("Starting server on :8080...")
	if err := router.Run(":8080"); err != nil {
		log.Fatalf("Server failed: %v", err)
	}
}

// handleCalibrate triggers a calibration run using all timestamps currently in the channel.
func (s *CalibrationServerState) handleCalibrate(c *gin.Context) {
	// Drain the channel to get all accumulated timestamps.
	var timestamps []int64
	for len(s.timestampCh) > 0 {
		select {
		case timestamp := <-s.timestampCh:
			timestamps = append(timestamps, timestamp)
		default:
			// This default case is to prevent blocking if the channel is emptied
			// by another concurrent process after the loop condition check.
		}
	}

	count := len(timestamps)
	if count == 0 {
		c.JSON(http.StatusBadRequest, gin.H{"error": "No timestamps accumulated. Need at least 1 timestamp to run calibration."})
		return
	}

	log.Printf("Calibration endpoint triggered, processing %d timestamps", count)

	// Process in a goroutine to avoid blocking the HTTP response.
	go func() {
		processCalibrationBatch(timestamps)
	}()

	c.JSON(http.StatusAccepted, gin.H{
		"message":         "Calibration started",
		"timestamp_count": count,
	})
}

// handleStatus reports the number of timestamps waiting in the queue.
func (s *CalibrationServerState) handleStatus(c *gin.Context) {
	count := len(s.timestampCh)
	c.JSON(http.StatusOK, gin.H{
		"accumulated_timestamps": count,
	})
}

// handleGetTimestamps returns a list of all timestamps in the channel.
func (s *CalibrationServerState) handleGetTimestamps(c *gin.Context) {
	var timestamps []int64
	for len(s.timestampCh) > 0 {
		select {
		case timestamp := <-s.timestampCh:
			timestamps = append(timestamps, timestamp)
		default:
			// This default case is to prevent blocking if the channel is emptied
			// by another concurrent process after the loop condition check.
		}
	}

	// Immediately repopulate the channel.
	go func() {
		for _, timestamp := range timestamps {
			s.timestampCh <- timestamp
		}
	}()

	c.JSON(http.StatusOK, gin.H{
		"timestamps": timestamps,
	})
}

// processMessage is the callback for handling incoming Pub/Sub messages.
func processMessage(ctx context.Context, timestampCh chan<- int64, message *pubsub.Message) {
	var data struct {
		Timestamp int64 `json:"timestamp"`
	}

	if err := json.Unmarshal(message.Data, &data); err != nil {
		log.Printf("Error unmarshaling message data: %v", err)
		message.Nack()
		return
	}

	log.Printf("Received timestamp from Pub/Sub: %d", data.Timestamp)

	// Send timestamp to the channel, non-blocking.
	select {
	case timestampCh <- data.Timestamp:
		// OK
	default:
		log.Printf("Warning: Timestamp channel is full, dropping timestamp %d", data.Timestamp)
	}

	message.Ack()
}

// processCalibrationBatch handles the logic for a single calibration run.
func processCalibrationBatch(timestamps []int64) {
	log.Printf("Starting calibration batch with %d timestamps", len(timestamps))

	// Create a unique temporary directory for this job.
	inputDir, err := os.MkdirTemp("/tmp", "calico_input_*")
	if err != nil {
		log.Printf("Error creating temporary input directory: %v", err)
		return
	}
	defer os.RemoveAll(inputDir) // Clean up the temp directory afterwards.
	log.Printf("Created temporary input directory: %s", inputDir)

	if err := populateInputDirectory(timestamps, inputDir); err != nil {
		log.Printf("Error populating input directory: %v", err)
		return
	}

	if err := runCalibration(inputDir); err != nil {
		log.Printf("Error running calibration: %v", err)
		return
	}

	log.Println("Calibration batch completed successfully")
}

// runCalibration executes the calico C++ binary.
func runCalibration(inputDir string) error {
	log.Println("Starting direct calico execution")

	outputDir := filepath.Join("/mnt/nfs/calibration", fmt.Sprintf("calico_output_%s", time.Now().Format("20060102-150405")))
	if err := os.MkdirAll(outputDir, 0755); err != nil {
		return fmt.Errorf("failed to create output directory: %w", err)
	}
	log.Printf("Created output directory: %s", outputDir)

	configSourceDir := "/mnt/nfs/calibration"
	configFiles := []string{"network_specification_file.json", "pattern_square_mm0.txt"}

	for _, f := range configFiles {
		src := filepath.Join(configSourceDir, f)
		dst := filepath.Join(inputDir, f)
		content, err := os.ReadFile(src)
		if err != nil {
			log.Printf("Warning: failed to read config file %s, may fail: %v", src, err)
			continue
		}
		if err := os.WriteFile(dst, content, 0644); err != nil {
			return fmt.Errorf("failed to write config file to %s: %w", dst, err)
		}
	}

	calicoPath := "/calico/build/calico"
	srcDir := "/calico/src/"

	args := []string{
		"--charuco",
		"--calibrate",
		fmt.Sprintf("--input=%s", inputDir),
		fmt.Sprintf("--output=%s", outputDir),
		fmt.Sprintf("--src-dir=%s", srcDir),
		"--max-external=25",
	}

	log.Printf("Running command: %s %s", calicoPath, args)

	cmd := exec.Command(calicoPath, args...)

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Printf("Error creating stdout pipe for calico: %v", err)
		return fmt.Errorf("could not get stdout pipe for calico: %w", err)
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		log.Printf("Error creating stderr pipe for calico: %v", err)
		return fmt.Errorf("could not get stderr pipe for calico: %w", err)
	}

	if err := cmd.Start(); err != nil {
		log.Printf("Error starting calico command: %v", err)
		return fmt.Errorf("calico execution failed to start: %w", err)
	}

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			log.Printf("[calico-stdout] %s", scanner.Text())
		}
	}()

	go func() {
		defer wg.Done()
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			log.Printf("[calico-stderr] %s", scanner.Text())
		}
	}()

	err = cmd.Wait()
	wg.Wait()

	if err != nil {
		return fmt.Errorf("calico execution failed: %w", err)
	}

	log.Printf("Calibration finished successfully. Results in %s", outputDir)
	return nil
}

// populateInputDirectory fetches images for the given timestamps and saves them to the input directory.
func populateInputDirectory(timestamps []int64, inputDir string) error {
	log.Printf("Populating input directory '%s' with %d timestamps", inputDir, len(timestamps))
	for i := 0; i < cameraCount; i++ {
		cameraDir := filepath.Join(inputDir, "data", fmt.Sprintf("camera_%d", i), "external")
		if err := os.MkdirAll(cameraDir, 0755); err != nil {
			return fmt.Errorf("failed to create camera directory: %w", err)
		}
	}

	for _, timestamp := range timestamps {
		for cameraIdx := 0; cameraIdx < cameraCount; cameraIdx++ {
			imgData, err := fetchImage(cameraIdx, timestamp)
			if err != nil {
				log.Printf("Warning: Failed to fetch image for camera %d at timestamp %d: %v", cameraIdx, timestamp, err)
				continue
			}

			filename := fmt.Sprintf("%d.jpg", timestamp)
			imgFilepath := filepath.Join(inputDir, "data", fmt.Sprintf("camera_%d", cameraIdx), "external", filename)
			if err := os.WriteFile(imgFilepath, imgData, 0644); err != nil {
				log.Printf("Warning: Failed to save image for camera %d: %v", cameraIdx, err)
				continue
			}
		}
	}
	return nil
}

// fetchImage retrieves a single image from the mjpeg service.
func fetchImage(cameraIndex int, timestamp int64) ([]byte, error) {
	url := fmt.Sprintf("%s/image/camera_%d/%d", mjpegServiceURL, cameraIndex, timestamp)
	resp, err := http.Get(url)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("unexpected status code %d from mjpeg service: %s", resp.StatusCode, string(body))
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read image data: %w", err)
	}
	return data, nil
}
