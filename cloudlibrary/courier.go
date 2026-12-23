package cloudlibrary

import (
	"cmp"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"fmt"
	"maps"
	"strconv"
)

// uploadResponses may return the next batch directly. Only go back to
// downloadRequests when that batch is exhausted (including a complete action).
func (u *upload) courier(ctx context.Context, job dict) error {
	const download, respond = "downloadRequests", "uploadResponses"
	op, target := download, str(job, "download-requests-url")
	common := u.common()
	common["session-id"] = job["session-id"]
	common["work-in-progress"] = false
	matchState := 12
	var sequence any = int64(0)
	doc := maps.Clone(common)
	for round := range u.cfg.maxCourierRounds {
		doc["match-state"] = matchState
		if op == download {
			doc["sequence-id"] = sequence
		}
		res, err := u.post(ctx, op, target, doc)
		// Once completion is reported, even an error in this batch must not
		// trigger deletion of the uploaded track.
		u.completed, _ = res["all-work-completed"].(bool)
		if err != nil {
			return err
		}
		if seq, ok := res["sequence-id"]; ok {
			sequence = seq
		}
		doc = maps.Clone(common)
		var payload []any
		for _, raw := range array(res, "payload") {
			item, ok := raw.(dict)
			if !ok || len(array(item, "actions")) == 0 {
				return protocolError(op, "malformed action batch")
			}
			if id, ok := item["cloud-id"].(int64); ok && id != int64(u.result.CloudID) {
				return protocolError(op, "unexpected cloud-id")
			}
			var actions []any
			for _, rawAction := range array(item, "actions") {
				a, _ := rawAction.(dict)
				switch str(a, "action") {
				case "hash-track", "get-fingerprint", "prepare-fingerprint", "upload-fingerprint":
					matchState = 13
				case "prepare-track", "upload-track":
					matchState = 5
				}
				response, err := u.action(ctx, a)
				if err != nil {
					return err
				}
				if response != nil {
					actions = append(actions, response)
				}
			}
			if len(actions) > 0 {
				payload = append(payload, dict{"cloud-id": u.result.CloudID, "actions": actions})
			}
		}
		if u.completed {
			return nil
		}
		if len(payload) > 0 {
			doc["payload"] = payload
			op, target = respond, str(job, "upload-responses-url")
		} else {
			op, target = download, str(job, "download-requests-url")
			if round+1 == u.cfg.maxCourierRounds {
				break
			}
			if err := u.wait(ctx, op, res); err != nil {
				return err
			}
		}
	}
	return protocolError(op, "courier round limit exceeded")
}

func (u *upload) action(ctx context.Context, a dict) (dict, error) {
	op := str(a, "action")
	out := dict{"action": op}
	if data, ok := a["response-data"]; ok {
		out["response-data"] = data
	}
	switch op {
	case "complete":
		if raw, exists := a["error"]; exists {
			code, ok := raw.(int64)
			if !ok {
				return nil, protocolError(op, "invalid error code")
			}
			if code != 0 {
				return nil, &ProtocolError{Op: op, Code: code, Err: ErrUploadRejected}
			}
		}
		return nil, nil
	case "get-fingerprint":
		out["fingerprint-type"] = cmp.Or(str(a, "fingerprint-type"), "partial")
		out["status"], out["error"] = int64(-50), int64(105)
	case "prepare-fingerprint", "upload-fingerprint":
		out["fingerprint-type"] = cmp.Or(str(a, "fingerprint-type"), "signature")
		sig := BuildMinimalShazamSignature(u.req.Metadata.DurationMS)
		if op == "prepare-fingerprint" {
			prepare(out, sig, "clean")
		} else if _, err := u.put(ctx, a, out, sig); err != nil {
			return nil, err
		}
	case "hash-track", "prepare-track", "upload-track":
		assets := object(a, "assets")
		if len(assets) == 0 {
			return nil, protocolError(op, "missing assets")
		}
		results := dict{}
		for _, kind := range []string{"artwork", "audio"} {
			spec := object(assets, kind)
			if spec == nil || (kind == "artwork" && len(u.req.Artwork) == 0) {
				continue
			}
			asset, err := u.asset(ctx, op, kind, spec)
			if err != nil {
				return nil, err
			}
			results[kind] = asset
		}
		if len(results) == 0 {
			return nil, protocolError(op, "no requested assets available")
		}
		out["assets"] = results
	default:
		return nil, protocolError("SGCourier", "unknown action "+op)
	}
	return out, nil
}

func prepare(out dict, p []byte, mode string) {
	out["status"] = 0
	out["file-size"] = len(p)
	out["hash-type"] = "md5"
	out["hash-value"] = fmt.Sprintf("%X", md5.Sum(p))
	out["upload-type"] = mode
}

func (u *upload) asset(ctx context.Context, op, kind string, spec dict) (dict, error) {
	out := dict{}
	payload := u.req.Artwork
	if kind == "audio" {
		payload = u.audio
	}
	switch op {
	case "hash-track":
		out["status"] = 0
		if kind == "audio" {
			payload = u.req.Audio
			if u.req.Metadata.Format == FormatM4A {
				var err error
				payload, err = ExtractMP4MdatPayload(payload)
				if err != nil {
					return nil, err
				}
			}
		}
		out["hash-type"] = "sha256"
		out["hash-value"] = fmt.Sprintf("%X", sha256.Sum256(payload))
	case "prepare-track":
		mode := cmp.Or(str(spec, "upload-type"), "clean")
		if kind == "audio" {
			if err := u.prepareAudio(ctx, mode, spec); err != nil {
				return nil, err
			}
			payload = u.audio
		}
		prepare(out, payload, mode)
	case "upload-track":
		n, err := u.put(ctx, spec, out, payload)
		if err != nil {
			return nil, err
		}
		if kind == "audio" {
			u.result.UploadedBytes += n
		} else {
			u.result.ArtworkBytes += n
		}
	}
	return out, nil
}

func (u *upload) prepareAudio(ctx context.Context, mode string, spec dict) error {
	r := &u.result
	r.ServerUploadType = mode
	r.ServerTargetCodec = str(spec, "codec")
	switch br := spec["bit-rate"].(type) {
	case int64:
		r.ServerTargetBR = int(br)
	case string:
		rate, err := strconv.Atoi(br)
		if err != nil {
			return protocolError("prepare-track", "invalid bit-rate")
		}
		r.ServerTargetBR = rate
	default:
		r.ServerTargetBR = 0
	}
	audio, m := u.req.Audio, u.req.Metadata
	if mode == "transcode" && u.req.Transcode != nil {
		p, err := u.req.Transcode(ctx, TranscodeRequest{
			UploadType: mode, TargetCodec: r.ServerTargetCodec, BitRateKbps: r.ServerTargetBR,
			Source: audio, Metadata: m,
		})
		if err != nil {
			return err
		}
		if len(p) > 0 {
			audio = p
		}
	}
	if u.req.StrictAppleMP4Padding {
		p, err := PadAppleStrictMP4(audio, m.GaplessDelay, m.GaplessDrain, m.GaplessDuration)
		if err != nil {
			return err
		}
		audio = p
	}
	u.audio = audio
	return nil
}
