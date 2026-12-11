//go:build go1.18
// +build go1.18

package azuread

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
)

func TestValidateParameters(t *testing.T) {
	passphrase := "somesecret"
	accessToken := "some-access-token"
	certificatepath := "/user/cert/cert.pfx"
	appid := "applicationclientid=someguid"
	certprop := "clientcertpath=" + certificatepath
	tests := []struct {
		name     string
		dsn      string
		expected *azureFedAuthConfig
	}{
		{
			name:     "no fed auth configured",
			dsn:      "server=someserver",
			expected: &azureFedAuthConfig{fedAuthLibrary: mssql.FedAuthLibraryReserved},
		},
		{
			name: "application with cert/key",
			dsn:  `sqlserver://service-principal-id%40tenant-id:somesecret@someserver.database.windows.net?fedauth=ActiveDirectoryApplication&` + certprop + "&" + appid,
			expected: &azureFedAuthConfig{
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
				clientID:            "service-principal-id",
				tenantID:            "tenant-id",
				certificatePath:     certificatepath,
				clientSecret:        passphrase,
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryApplication,
				applicationClientID: "someguid",
			},
		},
		{
			name: "application with cert/key missing tenant id",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryApplication;user id=service-principal-id;password=somesecret;" + certprop + ";" + appid,
			expected: &azureFedAuthConfig{
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
				clientID:            "service-principal-id",
				certificatePath:     certificatepath,
				clientSecret:        passphrase,
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryApplication,
				applicationClientID: "someguid",
			},
		},
		{
			name: "application with secret",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryServicePrincipal;user id=service-principal-id@tenant-id;password=somesecret;",
			expected: &azureFedAuthConfig{
				clientID:        "service-principal-id",
				tenantID:        "tenant-id",
				clientSecret:    passphrase,
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryServicePrincipal,
			},
		},
		{
			name: "user with password",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryPassword;user id=azure-ad-user@example.com;password=somesecret;" + appid,
			expected: &azureFedAuthConfig{
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				user:                "azure-ad-user@example.com",
				password:            passphrase,
				applicationClientID: "someguid",
				fedAuthWorkflow:     ActiveDirectoryPassword,
			},
		},
		{
			name: "managed identity without client id",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryMSI",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowMSI,
				fedAuthWorkflow: ActiveDirectoryMSI,
			},
		},
		{
			name: "managed identity with client id",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryManagedIdentity;user id=identity-client-id",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowMSI,
				clientID:        "identity-client-id",
				fedAuthWorkflow: ActiveDirectoryManagedIdentity,
			},
		},
		{
			name: "managed identity with resource id",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryManagedIdentity;resource id=/subscriptions/{guid}/resourceGroups/{resource-group-name}/{resource-provider-namespace}/{resource-type}/{resource-name}",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowMSI,
				resourceID:      "/subscriptions/{guid}/resourceGroups/{resource-group-name}/{resource-provider-namespace}/{resource-type}/{resource-name}",
				fedAuthWorkflow: ActiveDirectoryManagedIdentity,
			},
		},
		{
			name: "application with access token",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryServicePrincipalAccessToken;password=some-access-token;",
			expected: &azureFedAuthConfig{
				password:        accessToken,
				adalWorkflow:    mssql.FedAuthADALWorkflowNone,
				fedAuthWorkflow: ActiveDirectoryServicePrincipalAccessToken,
				fedAuthLibrary:  mssql.FedAuthLibrarySecurityToken,
			},
		},
		{
			name: "azure developer cli",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzureDeveloperCli",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryAzureDeveloperCli,
			},
		},
		{
			name: "azure pipelines",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=service-principal-id@tenant-id;serviceconnectionid=connection-id;systemtoken=system-token",
			expected: &azureFedAuthConfig{
				clientID:            "service-principal-id",
				tenantID:            "tenant-id",
				serviceConnectionID: "connection-id",
				systemAccessToken:   "system-token",
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryAzurePipelines,
			},
		},
		{
			name: "environment credential",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryEnvironment",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryEnvironment,
			},
		},
		{
			name: "workload identity",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryWorkloadIdentity",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryWorkloadIdentity,
			},
		},
		{
			name: "workload identity with user id",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryWorkloadIdentity;user id=service-principal-id@tenant-id",
			expected: &azureFedAuthConfig{
				clientID:        "service-principal-id",
				tenantID:        "tenant-id",
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryWorkloadIdentity,
			},
		},
		{
			name: "workload identity with credential options",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryWorkloadIdentity;additionallyallowedtenants=tenant1,tenant2;disableinstancediscovery=true;tokenfilepath=/tmp/token",
			expected: &azureFedAuthConfig{
				adalWorkflow:               mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:            ActiveDirectoryWorkloadIdentity,
				additionallyAllowedTenants: []string{"tenant1", "tenant2"},
				disableInstanceDiscovery:   true,
				tokenFilePath:              "/tmp/token",
			},
		},
		{
			name: "environment credential with options",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryEnvironment;disableinstancediscovery=true",
			expected: &azureFedAuthConfig{
				adalWorkflow:             mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:          ActiveDirectoryEnvironment,
				disableInstanceDiscovery: true,
			},
		},
		{
			name: "client assertion",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryClientAssertion;user id=service-principal-id@tenant-id;clientassertion=assertion-token",
			expected: &azureFedAuthConfig{
				clientID:        "service-principal-id",
				tenantID:        "tenant-id",
				clientAssertion: "assertion-token",
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryClientAssertion,
			},
		},
		{
			name: "on behalf of with secret",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryOnBehalfOf;user id=service-principal-id@tenant-id;password=somesecret;userassertion=user-token",
			expected: &azureFedAuthConfig{
				clientID:        "service-principal-id",
				tenantID:        "tenant-id",
				clientSecret:    passphrase,
				userAssertion:   "user-token",
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryOnBehalfOf,
			},
		},
		{
			name: "ADO.Net Authentication synonym for fedauth",
			dsn:  "server=someserver.database.windows.net;Authentication=ActiveDirectoryDefault",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow: ActiveDirectoryDefault,
			},
		},
		{
			name: "ADO.Net spaced auth name: Active Directory Password",
			dsn:  "server=someserver.database.windows.net;Authentication=Active Directory Password;user id=azure-ad-user@example.com;password=somesecret;" + appid,
			expected: &azureFedAuthConfig{
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				user:                "azure-ad-user@example.com",
				password:            passphrase,
				applicationClientID: "someguid",
				fedAuthWorkflow:     ActiveDirectoryPassword,
			},
		},
		{
			name: "ADO.Net spaced auth name: Active Directory Managed Identity",
			dsn:  "server=someserver.database.windows.net;Authentication=Active Directory Managed Identity;user id=identity-client-id",
			expected: &azureFedAuthConfig{
				adalWorkflow:    mssql.FedAuthADALWorkflowMSI,
				clientID:        "identity-client-id",
				fedAuthWorkflow: ActiveDirectoryManagedIdentity,
			},
		},
		{
			name:     "ADO.Net Sql Password means no fedauth",
			dsn:      "server=someserver.database.windows.net;Authentication=Sql Password;user id=sa;password=somesecret",
			expected: &azureFedAuthConfig{fedAuthLibrary: mssql.FedAuthLibraryReserved},
		},
	}
	for _, tst := range tests {
		config, err := parse(tst.dsn)
		if tst.expected == nil {
			if err == nil {
				t.Errorf("No error returned when error expected in test case '%s'", tst.name)
			}
			continue
		}
		if err != nil {
			t.Errorf("Error returned when none expected in test case '%s': %v", tst.name, err)
			continue
		}
		if tst.expected.fedAuthLibrary != mssql.FedAuthLibraryReserved {
			if tst.expected.fedAuthLibrary == 0 {
				tst.expected.fedAuthLibrary = mssql.FedAuthLibraryADAL
			}
		}
		// mssqlConfig is not idempotent due to pointers in it, plus we aren't testing its correctness here
		config.mssqlConfig = msdsn.Config{}
		if !reflect.DeepEqual(config, tst.expected) {
			t.Errorf("Captured parameters do not match in test case '%s'. Expected:%+v, Actual:%+v", tst.name, tst.expected, config)
		}
	}
}

func TestProvideActiveDirectoryTokenValidations(t *testing.T) {
	nonExistentCertPath := os.TempDir() + "non_existent_cert.pem"

	f, err := os.CreateTemp("", "malformed_cert.pem")
	if err != nil {
		t.Fatalf("create temporary file: %v", err)
	}
	if err = f.Truncate(0); err != nil {
		t.Fatalf("truncate temporary file: %v", err)
	}
	if _, err = f.Write([]byte("malformed")); err != nil {
		t.Fatalf("write to temporary file: %v", err)
	}
	if err = f.Close(); err != nil {
		t.Fatalf("close temporary file: %v", err)
	}
	malformedCertPath := f.Name()
	t.Cleanup(func() { _ = os.Remove(malformedCertPath) })

	tests := []struct {
		name                string
		dsn                 string
		expectedErr         error
		expectedErrContains string
	}{
		{
			name: "ActiveDirectoryServicePrincipal_cert_not_found",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryServicePrincipal` + "&" +
				`clientcertpath=` + nonExistentCertPath + "&" +
				`applicationclientid=someguid`,
			expectedErr: fs.ErrNotExist,
		},
		{
			name: "ActiveDirectoryServicePrincipal_cert_malformed",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryServicePrincipal` + "&" +
				`clientcertpath=` + malformedCertPath + "&" +
				`applicationclientid=someguid`,
			expectedErrContains: "error reading P12 data",
		},
	}
	for _, tst := range tests {
		t.Run(tst.name, func(t *testing.T) {
			config, err := parse(tst.dsn)
			if err != nil {
				t.Errorf("Unexpected parse error: %v", err)
				return
			}
			_, err = config.provideActiveDirectoryToken(context.Background(), "https://database.windows.net/", "authority/tenant")
			if err == nil {
				t.Errorf("Expected error but got nil")
				return
			}
			if tst.expectedErr != nil {
				if !errors.Is(err, tst.expectedErr) {
					t.Errorf("Expected error '%v' but got err = %v", tst.expectedErr, err)
				}
			}
			if tst.expectedErrContains != "" {
				if !strings.Contains(err.Error(), tst.expectedErrContains) {
					return
				}
			}
		})
	}
}

func TestProvideActiveDirectoryTokenSQLAudiences(t *testing.T) {
	tests := []struct {
		name     string
		spn      string
		resource string
	}{
		{"public", "https://database.windows.net/", "https://database.windows.net/"},
		{"government", "https://database.usgovcloudapi.net/", "https://database.usgovcloudapi.net/"},
		{"china", "https://database.chinacloudapi.cn/", "https://database.chinacloudapi.cn/"},
		{"without trailing slash", "https://database.windows.net", "https://database.windows.net"},
		{"existing scope", "https://database.windows.net/.default", "https://database.windows.net"},
		{"existing scope with trailing slash", "https://database.windows.net//.default", "https://database.windows.net/"},
		{"government scope", "https://database.usgovcloudapi.net//.default", "https://database.usgovcloudapi.net/"},
		{"china scope", "https://database.chinacloudapi.cn//.default", "https://database.chinacloudapi.cn/"},
		{"hostname case", "https://DATABASE.windows.net/", "https://DATABASE.windows.net/"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, workflow := range []string{ActiveDirectoryManagedIdentity, ActiveDirectoryDefault} {
				t.Run(workflow, func(t *testing.T) {
					// A local identity endpoint checks the actual requested resource without Entra credentials.
					requests := mockManagedIdentityEndpoint(t, tt.resource, "test-sql-token")
					clientID := uuid.NewString()
					t.Setenv("AZURE_TOKEN_CREDENTIALS", "ManagedIdentityCredential")
					t.Setenv("AZURE_CLIENT_ID", clientID)
					config := azureFedAuthConfig{
						fedAuthWorkflow: workflow,
						clientID:        clientID,
					}
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					token, err := config.provideActiveDirectoryToken(ctx, tt.spn, "authority/tenant")
					if err != nil {
						t.Fatal(err)
					}
					if token != "test-sql-token" {
						t.Fatalf("token = %q, want test-sql-token", token)
					}
					if got := requests.Load(); got != 1 {
						t.Fatalf("identity requests = %d, want 1", got)
					}
				})
			}
		})
	}
}

func TestProvideActiveDirectoryTokenRejectsNonSQLAudiences(t *testing.T) {
	for _, spn := range []string{
		"https://management.azure.com/",
		"https://graph.microsoft.com/",
		"https://vault.azure.net/",
		"https://management.usgovcloudapi.net/",
		"https://management.chinacloudapi.cn/",
		"https://custom.example/",
		"",
		"not-a-url",
		"http://database.windows.net/",
		"https://database.windows.net.attacker.example/",
		"https://database.windows.net@attacker.example/",
		"https://attacker.example/database.windows.net/",
		"https://database.windows.net:443/",
		"https://database.windows.net/other",
		"https://database.windows.net/?resource=https://graph.microsoft.com/",
		"https://database.windows.net/#fragment",
		"https://database.windows.net/.default/.default",
		"https://database.w\u0130ndows.net/",
		" https://database.windows.net/",
		"https://database.windows.net/\n",
	} {
		t.Run(spn, func(t *testing.T) {
			requests := mockManagedIdentityEndpoint(t, "", "test-non-sql-token")
			config := azureFedAuthConfig{
				fedAuthWorkflow: ActiveDirectoryManagedIdentity,
				clientID:        uuid.NewString(),
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			token, err := config.provideActiveDirectoryToken(ctx, spn, "authority/tenant")
			if err == nil || err.Error() != "azuread: unsupported SQL token audience" {
				t.Errorf("error = %v, want unsupported SQL token audience", err)
			}
			if token != "" {
				t.Error("unexpected token returned for a non-SQL audience")
			}
			if got := requests.Load(); got != 0 {
				t.Errorf("identity requests = %d, want 0", got)
			}
		})
	}
}

func TestProvideActiveDirectoryTokenChecksAudienceBeforeWorkflow(t *testing.T) {
	for _, workflow := range []string{
		ActiveDirectoryDefault,
		ActiveDirectoryIntegrated,
		ActiveDirectoryServicePrincipal,
		ActiveDirectoryApplication,
		ActiveDirectoryPassword,
		ActiveDirectoryMSI,
		ActiveDirectoryManagedIdentity,
		ActiveDirectoryInteractive,
		ActiveDirectoryDeviceCode,
		ActiveDirectoryAzCli,
		ActiveDirectoryAzureDeveloperCli,
		ActiveDirectoryAzurePipelines,
		ActiveDirectoryEnvironment,
		ActiveDirectoryWorkloadIdentity,
		ActiveDirectoryClientAssertion,
		ActiveDirectoryOnBehalfOf,
	} {
		t.Run(workflow, func(t *testing.T) {
			config := azureFedAuthConfig{fedAuthWorkflow: workflow}
			// Invalid authority input must never reach parsing or credential construction.
			token, err := config.provideActiveDirectoryToken(context.Background(), "https://graph.microsoft.com/", "")
			if err == nil || err.Error() != "azuread: unsupported SQL token audience" {
				t.Fatalf("error = %v, want unsupported SQL token audience", err)
			}
			if token != "" {
				t.Fatal("unexpected token returned for a non-SQL audience")
			}
		})
	}
}

func mockManagedIdentityEndpoint(t *testing.T, resource, token string) *atomic.Int32 {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if resource != "" && r.URL.Query().Get("resource") != resource {
			t.Errorf("resource = %q, want %q", r.URL.Query().Get("resource"), resource)
		}
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(map[string]string{
			"access_token": token,
			"expires_on":   fmt.Sprint(time.Now().Add(time.Hour).Unix()),
			"token_type":   "Bearer",
			"resource":     r.URL.Query().Get("resource"),
		})
		if err != nil {
			t.Errorf("encode identity response: %v", err)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("IDENTITY_ENDPOINT", server.URL)
	t.Setenv("IDENTITY_HEADER", "test-identity-header")
	t.Setenv("IDENTITY_SERVER_THUMBPRINT", "")
	t.Setenv("IMDS_ENDPOINT", "")
	t.Setenv("MSI_ENDPOINT", "")
	t.Setenv("MSI_SECRET", "")
	return &requests
}

func TestValidateParametersErrors(t *testing.T) {
	tests := []struct {
		name                string
		dsn                 string
		expectedErrContains string
	}{
		{
			name: "ActiveDirectoryAzurePipelines_missing_serviceconnectionid",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryAzurePipelines` + "&" +
				`systemtoken=token`,
			expectedErrContains: "Must provide 'serviceconnectionid' parameter or set AZURESUBSCRIPTION_SERVICE_CONNECTION_ID environment variable",
		},
		{
			name: "ActiveDirectoryAzurePipelines_missing_user_id",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`fedauth=ActiveDirectoryAzurePipelines` + "&" +
				`serviceconnectionid=conn-id` + "&" +
				`systemtoken=token`,
			expectedErrContains: "Must provide 'client id[@tenant id]' as username parameter or set AZURESUBSCRIPTION_CLIENT_ID environment variable",
		},
		{
			name: "ActiveDirectoryAzurePipelines_missing_systemtoken",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryAzurePipelines` + "&" +
				`serviceconnectionid=conn-id`,
			expectedErrContains: "Must provide 'systemtoken' parameter or set SYSTEM_ACCESSTOKEN environment variable",
		},
		{
			name: "ActiveDirectoryClientAssertion_missing_clientassertion",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryClientAssertion`,
			expectedErrContains: "Must provide 'clientassertion' parameter",
		},
		{
			name: "ActiveDirectoryOnBehalfOf_missing_userassertion",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryOnBehalfOf` + "&" +
				`password=secret`,
			expectedErrContains: "Must provide 'userassertion' parameter",
		},
		{
			name: "ActiveDirectoryOnBehalfOf_missing_client_auth",
			dsn: `sqlserver://someserver.database.windows.net?` +
				`user id=` + url.QueryEscape("my-app-id@my-tenant-id") + "&" +
				`fedauth=ActiveDirectoryOnBehalfOf` + "&" +
				`userassertion=user-token`,
			expectedErrContains: "Must provide one of 'password', 'clientcertpath', or 'clientassertion'",
		},
	}
	for _, tst := range tests {
		t.Setenv("SYSTEM_ACCESSTOKEN", "")                      // Clear any existing value to avoid conflicts
		t.Setenv("AZURESUBSCRIPTION_CLIENT_ID", "")             // Clear any existing value to avoid conflicts
		t.Setenv("AZURESUBSCRIPTION_TENANT_ID", "")             // Clear any existing value to avoid conflicts
		t.Setenv("AZURESUBSCRIPTION_SERVICE_CONNECTION_ID", "") // Clear any existing value to avoid conflicts

		t.Run(tst.name, func(t *testing.T) {
			_, err := parse(tst.dsn)
			if err == nil {
				t.Errorf("Expected parse error but got nil")
				return
			}
			if !strings.Contains(err.Error(), tst.expectedErrContains) {
				t.Errorf("Expected error to contain '%s' but got '%s'", tst.expectedErrContains, err.Error())
			}
		})
	}
}
func TestAzurePipelinesEnvironmentVariables(t *testing.T) {
	// Test Azure Pipelines with environment variables
	tests := []struct {
		name          string
		dsn           string
		envVars       map[string]string
		expected      *azureFedAuthConfig
		shouldError   bool
		errorContains string
	}{
		{
			name: "azure pipelines with env vars only",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;systemtoken=system-token",
			envVars: map[string]string{
				"AZURESUBSCRIPTION_CLIENT_ID":             "env-client-id",
				"AZURESUBSCRIPTION_TENANT_ID":             "env-tenant-id",
				"AZURESUBSCRIPTION_SERVICE_CONNECTION_ID": "env-connection-id",
			},
			expected: &azureFedAuthConfig{
				clientID:            "env-client-id",
				tenantID:            "env-tenant-id",
				serviceConnectionID: "env-connection-id",
				systemAccessToken:   "system-token",
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryAzurePipelines,
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
			},
		},
		{
			name: "azure pipelines connection string overrides env vars",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=conn-client-id@conn-tenant-id;serviceconnectionid=conn-connection-id;systemtoken=system-token",
			envVars: map[string]string{
				"AZURESUBSCRIPTION_CLIENT_ID":             "env-client-id",
				"AZURESUBSCRIPTION_TENANT_ID":             "env-tenant-id",
				"AZURESUBSCRIPTION_SERVICE_CONNECTION_ID": "env-connection-id",
			},
			expected: &azureFedAuthConfig{
				clientID:            "conn-client-id",
				tenantID:            "conn-tenant-id",
				serviceConnectionID: "conn-connection-id",
				systemAccessToken:   "system-token",
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryAzurePipelines,
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
			},
		},
		{
			name: "azure pipelines missing client id in both",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;systemtoken=system-token",
			envVars: map[string]string{
				"AZURESUBSCRIPTION_SERVICE_CONNECTION_ID": "env-connection-id",
			},
			shouldError:   true,
			errorContains: "Must provide 'client id[@tenant id]' as username parameter or set AZURESUBSCRIPTION_CLIENT_ID environment variable",
		},
		{
			name: "azure pipelines missing service connection id in both",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=conn-client-id;systemtoken=system-token",
			envVars: map[string]string{
				"AZURESUBSCRIPTION_CLIENT_ID": "env-client-id",
			},
			shouldError:   true,
			errorContains: "Must provide 'serviceconnectionid' parameter or set AZURESUBSCRIPTION_SERVICE_CONNECTION_ID environment variable",
		},
		{
			name: "azure pipelines with SYSTEM_ACCESSTOKEN env var",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=client-id@tenant-id;serviceconnectionid=connection-id",
			envVars: map[string]string{
				"SYSTEM_ACCESSTOKEN": "env-system-token",
			},
			expected: &azureFedAuthConfig{
				clientID:            "client-id",
				tenantID:            "tenant-id",
				serviceConnectionID: "connection-id",
				systemAccessToken:   "env-system-token",
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryAzurePipelines,
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
			},
		},
		{
			name: "azure pipelines systemtoken parameter overrides SYSTEM_ACCESSTOKEN env var",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=client-id@tenant-id;serviceconnectionid=connection-id;systemtoken=param-token",
			envVars: map[string]string{
				"SYSTEM_ACCESSTOKEN": "env-system-token",
			},
			expected: &azureFedAuthConfig{
				clientID:            "client-id",
				tenantID:            "tenant-id",
				serviceConnectionID: "connection-id",
				systemAccessToken:   "param-token",
				adalWorkflow:        mssql.FedAuthADALWorkflowPassword,
				fedAuthWorkflow:     ActiveDirectoryAzurePipelines,
				fedAuthLibrary:      mssql.FedAuthLibraryADAL,
			},
		},
		{
			name: "azure pipelines missing systemtoken in both",
			dsn:  "server=someserver.database.windows.net;fedauth=ActiveDirectoryAzurePipelines;user id=client-id@tenant-id;serviceconnectionid=connection-id",
			envVars: map[string]string{
				"AZURESUBSCRIPTION_CLIENT_ID": "env-client-id",
			},
			shouldError:   true,
			errorContains: "Must provide 'systemtoken' parameter or set SYSTEM_ACCESSTOKEN environment variable",
		},
	}

	for _, tst := range tests {
		t.Run(tst.name, func(t *testing.T) {
			t.Setenv("SYSTEM_ACCESSTOKEN", "")                      // Clear any existing value to avoid conflicts
			t.Setenv("AZURESUBSCRIPTION_CLIENT_ID", "")             // Clear any existing value to avoid conflicts
			t.Setenv("AZURESUBSCRIPTION_TENANT_ID", "")             // Clear any existing value to avoid conflicts
			t.Setenv("AZURESUBSCRIPTION_SERVICE_CONNECTION_ID", "") // Clear any existing value to avoid conflicts
			// Set environment variables
			for key, value := range tst.envVars {
				os.Setenv(key, value)
			}

			config, err := parse(tst.dsn)
			if tst.shouldError {
				if err == nil {
					t.Errorf("Expected error but got nil")
					return
				}
				if !strings.Contains(err.Error(), tst.errorContains) {
					t.Errorf("Expected error to contain '%s' but got '%s'", tst.errorContains, err.Error())
				}
				return
			}

			if err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			// mssqlConfig is not idempotent due to pointers in it, plus we are not testing its correctness here
			config.mssqlConfig = msdsn.Config{}
			if !reflect.DeepEqual(config, tst.expected) {
				t.Errorf("Captured parameters do not match. Expected:%+v, Actual:%+v", tst.expected, config)
			}
		})
	}
}
// TestADONetAuthenticationNames covers every value of SqlAuthenticationMethod,
// the enum behind ADO.Net's Authentication keyword. A typo in any adoNetAuthMap
// key would leave that method silently unmapped, so each is asserted rather
// than spot-checked.
func TestADONetAuthenticationNames(t *testing.T) {
	for _, tst := range []struct {
		ado  string
		want string
	}{
		{"Sql Password", ""}, // SQL auth: no federated workflow
		{"Active Directory Password", ActiveDirectoryPassword},
		{"Active Directory Integrated", ActiveDirectoryIntegrated},
		{"Active Directory Interactive", ActiveDirectoryInteractive},
		{"Active Directory Service Principal", ActiveDirectoryServicePrincipal},
		{"Active Directory Device Code Flow", ActiveDirectoryDeviceCode},
		{"Active Directory Managed Identity", ActiveDirectoryManagedIdentity},
		{"Active Directory MSI", ActiveDirectoryMSI},
		{"Active Directory Default", ActiveDirectoryDefault},
		{"Active Directory Workload Identity", ActiveDirectoryWorkloadIdentity},
	} {
		t.Run(tst.ado, func(t *testing.T) {
			dsn := "server=s.database.windows.net;Authentication=" + tst.ado +
				";user id=u@example.com;password=p;applicationclientid=someguid;clientid=cid"
			config, err := parse(dsn)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if config.fedAuthWorkflow != tst.want {
				t.Errorf("fedAuthWorkflow = %q, want %q", config.fedAuthWorkflow, tst.want)
			}
		})
	}

	// Casing is not significant in ADO.Net connection strings.
	for _, variant := range []string{"ACTIVE DIRECTORY DEFAULT", "active directory default"} {
		config, err := parse("server=s.database.windows.net;Authentication=" + variant)
		if err != nil {
			t.Fatalf("parse %q: %v", variant, err)
		}
		if config.fedAuthWorkflow != ActiveDirectoryDefault {
			t.Errorf("%q: fedAuthWorkflow = %q, want %q", variant, config.fedAuthWorkflow, ActiveDirectoryDefault)
		}
	}
}

// msdsn trims semicolon-style values but leaves URL query values as written, so
// only a URL DSN can deliver a padded authentication name to the lookup.
func TestAuthenticationNameSurroundingWhitespace(t *testing.T) {
	for _, tst := range []struct {
		name string
		enc  string
		want string
	}{
		{"ado name, trailing space", "Active+Directory+Default+", ActiveDirectoryDefault},
		{"ado name, leading space", "+Active+Directory+Default", ActiveDirectoryDefault},
		{"ado name, both", "%20Active%20Directory%20Default%20", ActiveDirectoryDefault},
		{"driver name, trailing space", "ActiveDirectoryDefault+", ActiveDirectoryDefault},
		{"ado name, no padding", "Active+Directory+Default", ActiveDirectoryDefault},
	} {
		t.Run(tst.name, func(t *testing.T) {
			config, err := parse("sqlserver://s.database.windows.net?fedauth=" + tst.enc)
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if config.fedAuthWorkflow != tst.want {
				t.Errorf("fedAuthWorkflow = %q, want %q", config.fedAuthWorkflow, tst.want)
			}
		})
	}
}
