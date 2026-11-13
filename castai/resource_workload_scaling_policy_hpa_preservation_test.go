package castai

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/castai/terraform-provider-castai/castai/sdk"
	mock_sdk "github.com/castai/terraform-provider-castai/castai/sdk/mock"
)

func TestWorkloadScalingPolicyHpaPreservesLiveTolerance(t *testing.T) {
	tests := []struct {
		name       string
		liveUp     *string
		wantUp     string
		removeDown bool
		adopt      bool
	}{
		{name: "rename", liveUp: lo.ToPtr("0.2"), wantUp: `"0.2"`},
		{name: "changed after plan", liveUp: lo.ToPtr("0.4"), wantUp: `"0.4"`},
		{name: "live tolerance absent"},
		{name: "direction removed", liveUp: lo.ToPtr("0.2"), wantUp: `"0.2"`, removeDown: true},
		{name: "adopt default", liveUp: lo.ToPtr("0.2"), wantUp: `"0.2"`, adopt: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resource := resourceWorkloadScalingPolicy()
			config := hpaValidationConfig(2, 4, 1)
			native := getFirstElem(getFirstElem(config, FieldHpaSettings), fieldNativeHpaSpec)
			behavior := getFirstElem(native, fieldBehavior)
			behavior[fieldScaleDown] = []any{map[string]any{fieldStabilizationWindowSeconds: 300}}

			prior := schema.TestResourceDataRaw(t, resource.Schema, config)
			settings, err := toHpaSettings(toSection(prior, FieldHpaSettings))
			require.NoError(t, err)

			policy := &sdk.WorkloadoptimizationV1WorkloadScalingPolicy{
				Id: "policy", Name: "example", ApplyType: "IMMEDIATE", HpaSettings: settings,
			}
			liveBehavior := settings.NativeHpaSpec.Behavior
			liveBehavior.ScaleUp.Tolerance = lo.ToPtr("0.2")
			liveBehavior.ScaleDown.Tolerance = lo.ToPtr("0.3")

			client := mock_sdk.NewMockClientInterface(gomock.NewController(t))
			meta := &ProviderConfig{api: &sdk.ClientWithResponses{ClientInterface: client}}
			clusterID := config[FieldClusterID].(string)
			client.EXPECT().WorkloadOptimizationAPIGetWorkloadScalingPolicy(gomock.Any(), clusterID, policy.Id).
				DoAndReturn(func(_ context.Context, _, _ string, _ ...sdk.RequestEditorFn) (*http.Response, error) {
					return httpJSONResponse(t, http.StatusOK, policy), nil
				}).AnyTimes()

			var state *terraform.InstanceState
			if test.adopt {
				mockDefaultPolicyConflict(t, client, clusterID, policy)
			} else {
				prior.SetId(policy.Id)
				require.Empty(t, resource.ReadContext(t.Context(), prior, meta))
				state = prior.State()
				config["name"] = "renamed"
			}
			if test.removeDown {
				delete(behavior, fieldScaleDown)
			}
			diff, err := resource.Diff(t.Context(), state, terraform.NewResourceConfigRaw(config), meta)
			require.NoError(t, err)
			require.NotNil(t, diff)
			apply, err := schema.InternalMap(resource.Schema).Data(state, diff)
			require.NoError(t, err)
			liveBehavior.ScaleUp.Tolerance = test.liveUp

			client.EXPECT().WorkloadOptimizationAPIUpdateWorkloadScalingPolicy(
				gomock.Any(), clusterID, policy.Id, gomock.Any(),
			).DoAndReturn(func(
				_ context.Context, _, _ string,
				request sdk.WorkloadOptimizationAPIUpdateWorkloadScalingPolicyJSONRequestBody,
				_ ...sdk.RequestEditorFn,
			) (*http.Response, error) {
				assert.Equal(t, config["name"], request.Name)
				wire := hpaBehaviorJSON(t, request.HpaSettings)
				require.Contains(t, wire, "scaleUp")
				assert.Equal(t, test.wantUp, string(wire["scaleUp"]["tolerance"]))
				if test.removeDown {
					assert.NotContains(t, wire, "scaleDown")
				} else {
					assert.Equal(t, `"0.3"`, string(wire["scaleDown"]["tolerance"]))
				}
				policy.Name = request.Name
				policy.HpaSettings = request.HpaSettings
				return httpJSONResponse(t, http.StatusOK, policy), nil
			})

			if test.adopt {
				require.Empty(t, resource.CreateContext(t.Context(), apply, meta))
				require.Equal(t, policy.Id, apply.Id())
			} else {
				require.Empty(t, resource.UpdateContext(t.Context(), apply, meta))
			}
		})
	}
}

func TestWorkloadScalingPolicyHpaFailedLiveRead(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       any
		readErr    error
		diagnostic string
	}{
		{
			name: "null body", status: http.StatusOK,
			diagnostic: "response does not contain the requested policy",
		},
		{
			name: "empty object", status: http.StatusOK, body: map[string]any{},
			diagnostic: "response does not contain the requested policy",
		},
		{
			name: "different policy", status: http.StatusOK, body: map[string]any{"id": "other"},
			diagnostic: "response does not contain the requested policy",
		},
		{
			name: "forbidden", status: http.StatusForbidden,
			diagnostic: "status=403",
		},
		{
			name: "cancelled", readErr: context.Canceled,
			diagnostic: "context canceled",
		},
	}
	for _, test := range tests {
		for _, operation := range []string{"update", "adopt"} {
			t.Run(operation+"/"+test.name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				config := hpaValidationConfig(2, 4, 1)
				clusterID := config[FieldClusterID].(string)
				policy := &sdk.WorkloadoptimizationV1WorkloadScalingPolicy{Id: "policy", Name: "example"}
				client := mock_sdk.NewMockClientInterface(gomock.NewController(t))
				meta := &ProviderConfig{api: &sdk.ClientWithResponses{ClientInterface: client}}

				read := client.EXPECT().WorkloadOptimizationAPIGetWorkloadScalingPolicy(gomock.Any(), clusterID, policy.Id)
				read.DoAndReturn(func(_ context.Context, _, _ string, _ ...sdk.RequestEditorFn) (*http.Response, error) {
					if test.readErr != nil {
						cancel()
						return nil, test.readErr
					}
					return httpJSONResponse(t, test.status, test.body), nil
				})

				resource := resourceWorkloadScalingPolicy()
				data := schema.TestResourceDataRaw(t, resource.Schema, config)
				apply := resourceWorkloadScalingPolicyCreate
				wantID := ""
				if operation == "adopt" {
					mockDefaultPolicyConflict(t, client, clusterID, policy)
				} else {
					wantID = policy.Id
					data.SetId(wantID)
					apply = resource.UpdateContext
				}

				diagnostics := apply(ctx, data, meta)
				assert.Equal(t, wantID, data.Id())
				require.True(t, diagnostics.HasError(), "expected an error diagnostic")
				assert.Contains(t, diagnostics[0].Summary, test.diagnostic)
			})
		}
	}
}

func TestWorkloadScalingPolicyRejectsEmptyID(t *testing.T) {
	tests := []struct {
		name  string
		adopt bool
	}{
		{name: "adopt default with HPA behavior", adopt: true},
		{name: "update without HPA behavior"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			resource := resourceWorkloadScalingPolicy()
			config := hpaValidationConfig(2, 4, 1)
			client := mock_sdk.NewMockClientInterface(gomock.NewController(t))
			meta := &ProviderConfig{api: &sdk.ClientWithResponses{ClientInterface: client}}

			apply := resourceWorkloadScalingPolicyUpdate
			if test.adopt {
				policy := &sdk.WorkloadoptimizationV1WorkloadScalingPolicy{Name: "example"}
				mockDefaultPolicyConflict(t, client, config[FieldClusterID].(string), policy)
				apply = resource.CreateContext
			} else {
				delete(config, FieldHpaSettings)
			}

			data := schema.TestResourceDataRaw(t, resource.Schema, config)
			diagnostics := apply(t.Context(), data, meta)
			require.True(t, diagnostics.HasError(), "expected an error diagnostic")
			assert.Contains(t, diagnostics[0].Summary, "empty ID")
			assert.Empty(t, data.Id())
		})
	}
}

func mockDefaultPolicyConflict(
	t *testing.T, client *mock_sdk.MockClientInterface, clusterID string,
	policy *sdk.WorkloadoptimizationV1WorkloadScalingPolicy,
) {
	t.Helper()
	client.EXPECT().WorkloadOptimizationAPICreateWorkloadScalingPolicy(gomock.Any(), clusterID, gomock.Any()).
		Return(httpJSONResponse(t, http.StatusConflict, nil), nil)
	summary := sdk.WorkloadoptimizationV1WorkloadScalingPolicy{Id: policy.Id, Name: policy.Name, IsDefault: true}
	list := sdk.WorkloadoptimizationV1ListWorkloadScalingPoliciesResponse{
		Items: []sdk.WorkloadoptimizationV1WorkloadScalingPolicy{summary},
	}
	client.EXPECT().WorkloadOptimizationAPIListWorkloadScalingPolicies(gomock.Any(), clusterID).
		Return(httpJSONResponse(t, http.StatusOK, list), nil)
}

func hpaBehaviorJSON(
	t *testing.T, settings *sdk.WorkloadoptimizationV1ScalingPolicyHPASettings,
) map[string]map[string]json.RawMessage {
	t.Helper()
	require.NotNil(t, settings)
	body, err := json.Marshal(settings.NativeHpaSpec.Behavior)
	require.NoError(t, err)
	var behavior map[string]map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &behavior))
	return behavior
}
