/*
Copyright 2020 The Machine Controller Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package anexia

import (
	"os"
	"time"

	"github.com/anexia/go-anxsdk"

	cloudproviderutil "k8c.io/machine-controller/pkg/cloudprovider/util"
	anxtypes "k8c.io/machine-controller/sdk/cloudprovider/anexia"
)

// getSDKClient creates a new go-anxsdk client. It is a variable so tests can
// point the provider at a fake client; production code never reassigns it.
var getSDKClient = newSDKClient

// httpClientTimeout specifies the timeout of each http request against the Anexia Engine.
const httpClientTimeout = 3 * time.Minute

// newSDKClient creates a new go-anxsdk client, reading the API token from the ANEXIA_TOKEN
func newSDKClient() anxsdk.ClientAPI {
	httpClient := cloudproviderutil.HTTPClientConfig{
		Timeout:   httpClientTimeout,
		LogPrefix: "[Anexia API]",
	}.New()

	return anxsdk.NewClient(
		anxsdk.WithAPIKey(os.Getenv(anxtypes.AnxTokenEnv)),
		anxsdk.WithHTTPClient(&httpClient),
	)
}
