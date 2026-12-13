// Command loopback checks the isolated Asterisk test extension. It has no
// destination argument and does not connect to any AI service.
package main

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"concierge/internal/budget"
	"concierge/pkg/asterisk"
)

func main() {
	if err := probe(); err != nil {
		log.Fatal(err)
	}
}
func probe() error {
	if os.Getenv("SIP_ENABLED") != "false" || os.Getenv("AMI_HOST") != "" && os.Getenv("AMI_HOST") != "127.0.0.1" || os.Getenv("AUDIO_SOCKET_PORT") != "" && os.Getenv("AUDIO_SOCKET_PORT") != "127.0.0.1:9092" {
		return errors.New("requires SIP_ENABLED=false and local AMI/AudioSocket")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 17*time.Second)
	defer cancel()
	c, err := asterisk.New()
	if err != nil {
		return err
	}
	defer c.Close()
	if !c.Ready(ctx) {
		return errors.New("AMI unavailable")
	}
	s, err := c.Dial(ctx, budget.TestNumber, 15, "")
	if err != nil {
		return err
	}
	defer c.Hangup(s)
	select {
	case <-s.Done:
		return errors.New("early hangup")
	case <-ctx.Done():
		return ctx.Err()
	case <-s.Ready:
		fmt.Println("AudioSocket connected")
	}
	for {
		select {
		case <-s.Done:
			return errors.New("no voice detected")
		case <-ctx.Done():
			return ctx.Err()
		case pcm := <-s.Input:
			for i := 0; i+1 < len(pcm); i += 2 {
				v := int16(binary.LittleEndian.Uint16(pcm[i:]))
				if v > 256 || v < -256 {
					fmt.Println("Audible test playback received")
					return nil
				}
			}
		}
	}
}
