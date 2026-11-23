//go:build e2e
// +build e2e

/*
Copyright (c) Amazon Web Services
Distributed under the terms of the MIT license
*/

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os/exec"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/gorilla/websocket"
)

var _ = Describe("WebSocket Proxy", func() {

	Describe("Basic connectivity", func() {
		It("should proxy WebSocket data to TCP backend and back", func() {
			// Port-forward the proxy to localhost
			portForwardCmd := exec.Command("kubectl", "port-forward", "pod/ws-proxy-e2e", "18080:8080")
			err := portForwardCmd.Start()
			Expect(err).NotTo(HaveOccurred())
			defer portForwardCmd.Process.Kill()

			// Wait for port-forward to establish
			time.Sleep(2 * time.Second)

			By("connecting via WebSocket")
			u := url.URL{Scheme: "ws", Host: "127.0.0.1:18080", Path: "/"}
			ws, _, err := websocket.DefaultDialer.Dial(u.String(), nil)
			Expect(err).NotTo(HaveOccurred())
			defer ws.Close()

			By("sending test data")
			testData := []byte("hello from e2e test")
			err = ws.WriteMessage(websocket.BinaryMessage, testData)
			Expect(err).NotTo(HaveOccurred())

			By("reading echo response")
			_, response, err := ws.ReadMessage()
			Expect(err).NotTo(HaveOccurred())
			Expect(string(response)).To(Equal(string(testData)))
		})

		It("should reject connections when at capacity", func() {
			portForwardCmd := exec.Command("kubectl", "port-forward", "pod/ws-proxy-e2e", "18081:8080")
			err := portForwardCmd.Start()
			Expect(err).NotTo(HaveOccurred())
			defer portForwardCmd.Process.Kill()

			time.Sleep(2 * time.Second)

			u := url.URL{Scheme: "ws", Host: "127.0.0.1:18081", Path: "/"}

			By("filling up to max connections")
			var conns []*websocket.Conn
			for i := 0; i < 10; i++ {
				ws, _, err := websocket.DefaultDialer.Dial(u.String(), nil)
				if err != nil {
					break
				}
				conns = append(conns, ws)
			}
			defer func() {
				for _, c := range conns {
					c.Close()
				}
			}()

			By("attempting one more connection (should be rejected)")
			_, resp, err := websocket.DefaultDialer.Dial(u.String(), nil)
			if err == nil {
				Fail("expected connection to be rejected at capacity")
			}
			if resp != nil {
				Expect(resp.StatusCode).To(Equal(http.StatusTooManyRequests))
			}
		})

		It("should report healthy on /health endpoint", func() {
			cmd := exec.Command("kubectl", "exec", "ws-proxy-e2e", "-c", "ws-proxy",
				"--", "/ws-proxy", "--healthcheck")
			output, err := cmd.CombinedOutput()
			Expect(err).NotTo(HaveOccurred(), fmt.Sprintf("health check failed: %s", output))
		})

		It("should report activity while a connection is open and freeze it afterwards", func() {
			portForwardCmd := exec.Command("kubectl", "port-forward", "pod/ws-proxy-e2e", "18083:8080")
			err := portForwardCmd.Start()
			Expect(err).NotTo(HaveOccurred())
			defer portForwardCmd.Process.Kill()

			time.Sleep(2 * time.Second)

			// The operator prefixes the workspace's base path to its probe path; read
			// the endpoint the way the probe will.
			activityURL := "http://127.0.0.1:18083/workspaces/e2e/ws-proxy-e2e/activity"
			// Sessions the earlier specs closed through a killed port-forward can
			// still be draining; start from zero so their closes cannot move the time.
			Eventually(func() (int, error) {
				return activeConnections("http://127.0.0.1:18083/health")
			}, 10*time.Second, 200*time.Millisecond).Should(Equal(0))
			before := readActivity(activityURL)

			By("opening a connection")
			u := url.URL{Scheme: "ws", Host: "127.0.0.1:18083", Path: "/"}
			ws, _, err := websocket.DefaultDialer.Dial(u.String(), nil)
			Expect(err).NotTo(HaveOccurred())
			// An echoed frame proves the session has opened its tunnel to the target.
			Expect(ws.WriteMessage(websocket.BinaryMessage, []byte("ping"))).To(Succeed())
			_, echoed, err := ws.ReadMessage()
			Expect(err).NotTo(HaveOccurred())
			Expect(string(echoed)).To(Equal("ping"))

			// The timestamp has second resolution, so wait past one tick.
			time.Sleep(1100 * time.Millisecond)
			during := readActivity(activityURL)
			Expect(during).To(BeTemporally(">", before), "an open connection should report the current time")

			By("closing the connection")
			ws.Close()
			// A port-forward propagates the close with some delay; the proxy's own
			// count says when the session is gone.
			Eventually(func() (int, error) {
				return activeConnections("http://127.0.0.1:18083/health")
			}, 10*time.Second, 200*time.Millisecond).Should(Equal(0))
			closed := readActivity(activityURL)
			Expect(closed).To(BeTemporally(">=", during))

			time.Sleep(1100 * time.Millisecond)
			Expect(readActivity(activityURL)).To(BeTemporally("==", closed), "the time should stop at the close")
		})

		It("should report the target reachable on /health/target", func() {
			portForwardCmd := exec.Command("kubectl", "port-forward", "pod/ws-proxy-e2e", "18082:8080")
			err := portForwardCmd.Start()
			Expect(err).NotTo(HaveOccurred())
			defer portForwardCmd.Process.Kill()

			time.Sleep(2 * time.Second)

			resp, err := http.Get("http://127.0.0.1:18082/health/target")
			Expect(err).NotTo(HaveOccurred())
			defer resp.Body.Close()

			Expect(resp.StatusCode).To(Equal(http.StatusOK))
		})
	})
})

// readActivity returns the lastActiveTimestamp the proxy reports at activityURL.
func readActivity(activityURL string) time.Time {
	GinkgoHelper()
	resp, err := http.Get(activityURL)
	Expect(err).NotTo(HaveOccurred())
	defer resp.Body.Close()
	Expect(resp.StatusCode).To(Equal(http.StatusOK))

	var body struct {
		LastActiveTimestamp string `json:"lastActiveTimestamp"`
	}
	Expect(json.NewDecoder(resp.Body).Decode(&body)).To(Succeed())
	ts, err := time.Parse(time.RFC3339, body.LastActiveTimestamp)
	Expect(err).NotTo(HaveOccurred(), "lastActiveTimestamp %q is not RFC3339", body.LastActiveTimestamp)
	return ts
}

// activeConnections returns the proxy's open-session count from /health. A failed
// read is returned rather than asserted, so an Eventually polling it retries.
func activeConnections(healthURL string) (int, error) {
	resp, err := http.Get(healthURL)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	var body struct {
		ActiveConnections int `json:"activeConnections"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	return body.ActiveConnections, nil
}
