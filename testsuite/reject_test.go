// Tests for the /device/reject fault injection (#465): the mock device refusing a write.
//
// The platform's closed loop has to show a revert that the device refused as a failure. Every SPV
// used to be accepted, so that path could not be exercised end to end. The agent already turns a
// CPE SOAP Fault into a `failed` ack ("device rejected write: ..."); these tests pin the mock side:
// a rejected write answers with that fault and changes nothing, and the list is empty by default.
package main

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// agentFault mirrors the part of the agent's cwmp.Fault (goagent/internal/cwmp/rpc.go) that it
// reads: detail > cwmp:Fault > FaultString becomes the ack's "device rejected write: <text>".
type agentFault struct {
	Body struct {
		Fault *struct {
			Detail struct {
				CWMPFault struct {
					FaultCode   string `xml:"FaultCode"`
					FaultString string `xml:"FaultString"`
				} `xml:"Fault"`
			} `xml:"detail"`
		} `xml:"Fault"`
		SetParameterValuesResponse *struct{} `xml:"SetParameterValuesResponse"`
	} `xml:"Body"`
}

func parseAnswer(t *testing.T, envelope string) agentFault {
	t.Helper()
	var env agentFault
	if err := xml.Unmarshal([]byte(envelope), &env); err != nil {
		t.Fatalf("answer is not a SOAP envelope: %v\n%s", err, envelope)
	}
	return env
}

func TestTheRejectListIsEmptyByDefault(t *testing.T) {
	dev := testDevice(t)
	if got := dev.rejectList(); len(got) != 0 {
		t.Fatalf("reject list = %v, want empty", got)
	}
	answer := answerSPV(dev, "1", [][2]string{{refSignalPowerPath, "-20"}})
	if parseAnswer(t, answer).Body.SetParameterValuesResponse == nil {
		t.Fatalf("a write must be accepted by default, got:\n%s", answer)
	}
}

func TestARejectedWriteAnswersWithAFaultAndChangesNothing(t *testing.T) {
	dev := testDevice(t)
	before := dev.get([]string{refSignalPowerPath, sinrPath})
	dev.setRejects([]string{refSignalPowerPath})

	// CWMP SetParameterValues is all-or-nothing: one rejected path refuses the whole set.
	answer := answerSPV(dev, "7", [][2]string{{sinrPath, "-3.0"}, {refSignalPowerPath, "-20"}})

	env := parseAnswer(t, answer)
	if env.Body.Fault == nil {
		t.Fatalf("want a SOAP Fault, got:\n%s", answer)
	}
	fault := env.Body.Fault.Detail.CWMPFault
	if fault.FaultCode != "9008" {
		t.Errorf("FaultCode = %q, want 9008", fault.FaultCode)
	}
	if !strings.Contains(fault.FaultString, refSignalPowerPath) {
		t.Errorf("FaultString %q must name the refused path; it is what the operator sees", fault.FaultString)
	}
	if after := dev.get([]string{refSignalPowerPath, sinrPath}); after[0] != before[0] || after[1] != before[1] {
		t.Fatalf("a refused write changed the device: before %v, after %v", before, after)
	}
}

func TestClearingTheRejectListAcceptsWritesAgain(t *testing.T) {
	dev := testDevice(t)
	dev.setRejects([]string{refSignalPowerPath})
	dev.setRejects(nil)

	answer := answerSPV(dev, "2", [][2]string{{refSignalPowerPath, "-20"}})

	if parseAnswer(t, answer).Body.SetParameterValuesResponse == nil {
		t.Fatalf("want a SetParameterValuesResponse, got:\n%s", answer)
	}
	if got := dev.get([]string{refSignalPowerPath}); got[0][1] != "-20" {
		t.Fatalf("value = %q, want -20", got[0][1])
	}
}

func TestPostDeviceRejectReplacesTheListAndGetReadsIt(t *testing.T) {
	dev := testDevice(t)
	dev.setRejects([]string{"Device.Old"})

	rec := httptest.NewRecorder()
	deviceRejectHandler(dev)(rec, httptest.NewRequest(http.MethodPost, "/device/reject",
		strings.NewReader(`{"paths": ["`+refSignalPowerPath+`"]}`)))
	if rec.Code != http.StatusOK || decode(t, rec)["ok"] != true {
		t.Fatalf("POST: status %d body %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	deviceRejectHandler(dev)(rec, httptest.NewRequest(http.MethodGet, "/device/reject", nil))
	paths, _ := decode(t, rec)["paths"].([]any)
	if len(paths) != 1 || paths[0] != refSignalPowerPath {
		t.Fatalf("GET paths = %v, want only %s (POST replaces, it does not add)", paths, refSignalPowerPath)
	}
}

func TestPostDeviceRejectWithAnEmptyListClearsIt(t *testing.T) {
	dev := testDevice(t)
	dev.setRejects([]string{refSignalPowerPath})

	rec := httptest.NewRecorder()
	deviceRejectHandler(dev)(rec, httptest.NewRequest(http.MethodPost, "/device/reject",
		strings.NewReader(`{"paths": []}`)))

	if rec.Code != http.StatusOK || len(dev.rejectList()) != 0 {
		t.Fatalf("status %d, list %v: want 200 and an empty list", rec.Code, dev.rejectList())
	}
}

func TestPostDeviceRejectWithoutPathsIsARequestError(t *testing.T) {
	// `{}` must not read as "clear": a typo in a test's cleanup would then leave the device
	// refusing writes for the next test with nothing saying so.
	for _, body := range []string{`{}`, `{"path": ["x"]}`, `not json`, `{"paths": "x"}`} {
		dev := testDevice(t)
		dev.setRejects([]string{refSignalPowerPath})
		rec := httptest.NewRecorder()
		deviceRejectHandler(dev)(rec, httptest.NewRequest(http.MethodPost, "/device/reject",
			strings.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %s: status = %d, want 400", body, rec.Code)
		}
		if len(dev.rejectList()) != 1 {
			t.Errorf("body %s: a refused request changed the list to %v", body, dev.rejectList())
		}
	}
}

func TestDeviceRejectRefusesOtherMethods(t *testing.T) {
	rec := httptest.NewRecorder()
	deviceRejectHandler(testDevice(t))(rec, httptest.NewRequest(http.MethodDelete, "/device/reject", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}

func TestBothMuxesServeDeviceReject(t *testing.T) {
	dev := testDevice(t)
	muxes := map[string]http.Handler{
		"cloudMux":     cloudMux(&state{acks: map[string]string{}, snapshotParams: map[string]any{}}, dev),
		"acsHealthMux": acsHealthMux(dev, t.TempDir(), "acsftp", "http://agent:7547/"),
	}
	for name, mux := range muxes {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/device/reject", nil))
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status = %d, want 200", name, rec.Code)
		}
	}
}

func TestFleetDeviceRejectNeedsTheSelectorAndStaysPerDevice(t *testing.T) {
	_, devices := fleetTestState(t)
	handler := deviceRejectMux(devices)

	rec := httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodPost, "/device/reject",
		strings.NewReader(`{"paths": ["`+refSignalPowerPath+`"]}`)))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("selector-less POST status = %d, want 400", rec.Code)
	}

	rec = httptest.NewRecorder()
	handler(rec, httptest.NewRequest(http.MethodPost, "/device/reject?device="+fleetSerial2,
		strings.NewReader(`{"paths": ["`+refSignalPowerPath+`"]}`)))
	if rec.Code != http.StatusOK {
		t.Fatalf("selector POST status = %d", rec.Code)
	}
	if len(devices[1].rejectList()) != 1 || len(devices[0].rejectList()) != 0 {
		t.Fatalf("lists: device0 %v, device1 %v; want only device 1 refusing",
			devices[0].rejectList(), devices[1].rejectList())
	}
}
