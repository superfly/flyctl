package flypg

import (
	"context"
	"fmt"
	"net/url"
	"reflect"

	"github.com/superfly/flyctl/iostreams"
	"github.com/vektah/gqlparser/v2/gqlerror"

	extensions_core "github.com/superfly/flyctl/internal/command/extensions/core"
)

func CreateTigrisBucket(ctx context.Context, config *CreateClusterInput) error {
	if !config.BackupsEnabled {
		return nil
	}

	var (
		io = iostreams.FromContext(ctx)
	)
	fmt.Fprintln(io.Out, "Creating Tigris bucket for backup storage")

	options := map[string]any{
		"Public":     false,
		"Accelerate": false,
	}
	options["website"] = map[string]any{
		"domain_name": "",
	}
	name := config.AppName + "-postgres"
	params := extensions_core.ExtensionParams{
		AppName:      config.AppName,
		Organization: config.Organization,
		Provider:     "tigris",
		OverrideName: &name,
	}
	params.Options = options

	var extension extensions_core.Extension
	for index := 1; ; index++ {
		var err error
		extension, err = extensions_core.ProvisionExtension(ctx, params)
		if err == nil {
			break
		}
		if !tigrisBucketNameTaken(err) {
			return err
		}
		name = fmt.Sprintf("%s-postgres-%d", config.AppName, index)
	}

	environment := extension.Data.Environment
	if environment == nil || reflect.ValueOf(environment).IsNil() {
		return nil
	}

	env := extension.Data.Environment.(map[string]any)

	accessKeyId, ok := env["AWS_ACCESS_KEY_ID"].(string)
	if !ok || accessKeyId == "" {
		return fmt.Errorf("AWS_ACCESS_KEY_ID is unset")
	}

	accessSecret, ok := env["AWS_SECRET_ACCESS_KEY"].(string)
	if !ok || accessSecret == "" {
		return fmt.Errorf("AWS_SECRET_ACCESS_KEY is unset")
	}

	endpoint, ok := env["AWS_ENDPOINT_URL_S3"].(string)
	if !ok || endpoint == "" {
		return fmt.Errorf("AWS_ENDPOINT_URL_S3 is unset")
	}

	bucketName, ok := env["BUCKET_NAME"].(string)
	if !ok || bucketName == "" {
		return fmt.Errorf("BUCKET_NAME is unset")
	}

	bucketDirectory := config.AppName

	endpointURL, err := url.Parse(endpoint)
	if err != nil {
		return err
	}

	endpointURL.User = url.UserPassword(accessKeyId, accessSecret)
	endpointURL.Path = "/" + bucketName + "/" + bucketDirectory
	config.BarmanSecret = endpointURL.String()

	return nil
}

// Fly checks add-on name uniqueness before calling Tigris. Only retry that
// validation failure. A provider refusal can already have issued a key.
func tigrisBucketNameTaken(err error) bool {
	list, ok := err.(gqlerror.List)
	if !ok || len(list) != 1 || list[0] == nil {
		return false
	}
	e := list[0]

	return e.Path.String() == "createAddOn" && e.Extensions["code"] == "UNPROCESSABLE" &&
		e.Message == "Validation failed: Name has already been taken"
}
