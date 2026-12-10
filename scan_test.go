package main

import (
	"reflect"
	"testing"
)

func TestFindJoins(t *testing.T) {
	pipeline, err := parseExtJSONArray(`[
		{"$lookup":{"from":"a","localField":"x","foreignField":"y","as":"o"}},
		{"$facet":{"f":[{"$lookup":{"from":"b","let":{},"pipeline":[{"$unionWith":"c"}],"as":"o"}}]}},
		{"$unionWith":{"coll":"d","pipeline":[]}},
		{"$graphLookup":{"from":"e","startWith":"$x","connectFromField":"x","connectToField":"z","as":"o"}},
		{"$match":{"from":"f"}}]`)
	if err != nil {
		t.Fatal(err)
	}
	want := []join{{"$lookup", "a", "y"}, {"$lookup", "b", ""}, {"$unionWith", "c", ""}, {"$unionWith", "d", ""}, {"$graphLookup", "e", "z"}}
	if got := findJoins(pipeline); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestSamplePipeline(t *testing.T) {
	for input, want := range map[string]bool{
		`[]`:                                  true,
		`[{"$project":{"a":1}}]`:              true,
		`[{"$match":{}},{"$limit":5}]`:        true,
		`[{"$limit":5},{"$group":{"_id":1}}]`: true,
		`[{"$limit":9000000}]`:                false,
		`[{"$match":{"a":1}},{"$limit":5}]`:   false,
		`[{"$sort":{"a":1}},{"$limit":5}]`:    false,
		`[{"$group":{"_id":"$a"}}]`:           false,
	} {
		pipeline, err := parseExtJSONArray(input)
		if err != nil {
			t.Fatal(err)
		}
		if got := samplePipeline(pipeline, 100); got != want {
			t.Errorf("%s: got %v, want %v", input, got, want)
		}
	}
}

func TestReadPlanIgnoresRejectedPlans(t *testing.T) {
	doc, err := parseExtJSONDoc(`{"stages":[{"$cursor":{"queryPlanner":{"namespace":"db.users",
		"winningPlan":{"queryPlan":{"stage":"FETCH","inputStage":{"stage":"IXSCAN","indexName":"a_1"}}},
		"rejectedPlans":[{"stage":"COLLSCAN"}]}}}]}`)
	if err != nil {
		t.Fatal(err)
	}
	want := plan{stages: []string{"FETCH", "IXSCAN"}, indexes: []string{"a_1"}}
	if got := readPlan(doc); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
