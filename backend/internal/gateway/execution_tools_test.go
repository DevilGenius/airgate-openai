package gateway

import (
	"encoding/json/v2"
	"testing"

	"github.com/DevilGenius/airgate-sdk/execution"
	"github.com/DevilGenius/airgate-sdk/metering"
)

func TestSparseToolSnapshotsIgnoreMissingImageResults(t *testing.T) {
	var meter apiMeter
	result := execution.Result{Usage: &metering.Measurement{Complete: true, Items: []metering.Item{{Dimensions: map[string]string{}, Attributes: map[string]string{}}}}}
	meter.observeTools("response.output_item.done", []byte(`{"output_index":0,"item":{"type":"web_search_call"}}`), &result)
	meter.observeTools("response.output_item.done", []byte(`{"output_index":1,"item":{"type":"web_search_call","id":"b"}}`), &result)
	meter.observeTools("response.completed", []byte(`{"response":{"output":[{"type":"web_search_call","id":"a"},{"type":"web_search_call"},{"type":"image_generation_call","id":"missing","status":"completed"}]}}`), &result)
	if !result.Usage.Complete || result.Usage.Items[0].Dimensions[metering.SearchRequests] != "2" || result.Usage.Items[0].Dimensions[metering.OutputImages] != "" {
		t.Fatal(result.Usage)
	}
}

func TestImageMeterWaitsForNonemptyResult(t *testing.T) {
	var meter apiMeter
	var result execution.Result
	meter.observeTools("response.output_item.done", []byte(`{"output_index":0,"item":{"type":"image_generation_call","id":"i","status":"completed","result":""}}`), &result)
	if result.Usage != nil {
		t.Fatal("empty image created usage", result.Usage)
	}
	meter.observeTools("response.completed", []byte(`{"response":{"output":[{"type":"image_generation_call","id":"i","result":"YQ==","size":"1024x1024"}]}}`), &result)
	if result.Usage == nil || result.Usage.Items[0].Dimensions[metering.OutputImages] != "1" {
		t.Fatal("late image result not counted", result.Usage)
	}
}

func TestHostedToolMeterDeduplicatesCumulativeOutput(t *testing.T) {
	var meter apiMeter
	var result execution.Result
	for _, frame := range []string{
		`{"type":"response.output_item.done","output_index":0,"item":{"id":"s1","type":"web_search_call","status":"completed"}}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"id":"s2","type":"web_search_call","status":"completed"}}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"id":"i","type":"image_generation_call","size":"1024x1024","result":"YQ=="}}`,
		`{"type":"response.completed","response":{"usage":{"input_tokens":10,"input_tokens_details":{"cached_tokens":1},"output_tokens":20},"output":[{"id":"s1","type":"web_search_call","status":"completed"},{"id":"s2","type":"web_search_call","status":"completed"},{"id":"i","type":"image_generation_call","result":"YQ=="},{"id":"s3","type":"web_search_call","status":"failed"},{"type":"function_call","name":"web_search"},{"type":"file_search_call","id":"f"},{"type":"code_interpreter_call","id":"c"},{"type":"mcp_call","id":"m","error":"failed"},{"type":"mcp_call","id":"success","status":"completed"}]}}`,
	} {
		var event responseEvent
		if err := json.Unmarshal([]byte(frame), &event); err != nil {
			t.Fatal(err)
		}
		if err := meter.updateUsage(&result, event.usageEnvelope, "responses"); err != nil {
			t.Fatal(err)
		}
		meter.observeTools(event.Type, []byte(frame), &result)
		if event.Type == "response.output_item.done" && (result.Usage == nil || result.Usage.Complete) {
			t.Fatal("token counters missing", result.Usage)
		}
	}
	if result.Usage == nil || !result.Usage.Complete {
		t.Fatal(result.Usage)
	}
	for d, want := range map[string]string{metering.SearchRequests: "2", metering.OutputImages: "1", metering.FileSearchRequests: "1", metering.CodeInterpreterCalls: "1", metering.MCPCalls: "1", "input": "9", "output": "20"} {
		if got := result.Usage.Items[0].Dimensions[d]; got != want {
			t.Errorf("%s=%s; want %s", d, got, want)
		}
	}
}
