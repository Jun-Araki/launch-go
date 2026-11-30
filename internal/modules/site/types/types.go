// Package types contains all type definitions for the site module
package types

import (
	"database/sql/driver"
	"fmt"

	"github.com/kkz6/launch-go/internal/pkg/enumtypes"
)

// =============================================================================
// SiteType
// =============================================================================

// SiteType represents the type of site (Laravel, WordPress, Static, Generic)
type SiteType string

const (
	SiteTypeLaravel    SiteType = "laravel"
	SiteTypeWordpress  SiteType = "wordpress"
	SiteTypeStatic     SiteType = "static"
	SiteTypeGeneric    SiteType = "generic"
	SiteTypePhpMyAdmin SiteType = "phpmyadmin"
)

var allSiteTypes = []SiteType{
	SiteTypeLaravel, SiteTypeWordpress, SiteTypeStatic, SiteTypeGeneric, SiteTypePhpMyAdmin,
}

var siteTypeLabels = map[SiteType]string{
	SiteTypeLaravel:    "Laravel",
	SiteTypeWordpress:  "Wordpress",
	SiteTypeStatic:     "Static",
	SiteTypeGeneric:    "Generic",
	SiteTypePhpMyAdmin: "phpMyAdmin",
}

func (s SiteType) String() string {
	return string(s)
}

func (s SiteType) Label() string {
	return enumtypes.Label(s, siteTypeLabels, string(s))
}

func (s SiteType) IsValid() bool {
	return enumtypes.IsValid(s, allSiteTypes...)
}

func (s SiteType) HasEnvironment() bool {
	switch s {
	case SiteTypeLaravel, SiteTypeWordpress:
		return true
	}

	return false
}

func (s SiteType) RequiresGitAccount() bool {
	return s != SiteTypeWordpress && s != SiteTypePhpMyAdmin
}

// GetDefaultWebFolder returns the default web folder for the site type
func (s SiteType) GetDefaultWebFolder() string {
	if s == SiteTypeWordpress || s == SiteTypePhpMyAdmin {
		return "/"
	}
	return "public"
}

func (s *SiteType) Scan(value interface{}) error {
	return enumtypes.Scan(s, value)
}

func (s SiteType) Value() (driver.Value, error) {
	return enumtypes.Value(s)
}

// GetDatabaseEnvVarNames returns environment variable names for database configuration
func (s SiteType) GetDatabaseEnvVarNames() map[string]string {
	if s == SiteTypeWordpress {
		return map[string]string{
			"database":   "DB_NAME",
			"username":   "DB_USER",
			"password":   "DB_PASSWORD",
			"host":       "DB_HOST",
			"port":       "",
			"connection": "",
		}
	}

	return map[string]string{
		"database":   "DB_DATABASE",
		"username":   "DB_USERNAME",
		"password":   "DB_PASSWORD",
		"host":       "DB_HOST",
		"port":       "DB_PORT",
		"connection": "DB_CONNECTION",
	}
}

// GetDefaultAttributes returns default configuration for the site type
func (s SiteType) GetDefaultAttributes(zeroDowntime bool) map[string]interface{} {
	switch s {
	case SiteTypeLaravel:
		return s.laravelDefaults(zeroDowntime)
	case SiteTypeStatic:
		return s.staticDefaults(zeroDowntime)
	case SiteTypeWordpress:
		return s.wordpressDefaults()
	case SiteTypePhpMyAdmin:
		return s.phpmyadminDefaults()
	default:
		return map[string]interface{}{}
	}
}

func (s SiteType) laravelDefaults(zeroDowntime bool) map[string]interface{} {
	installScript := `echo '** Install dependencies **'
composer install --no-dev --no-interaction --prefer-dist --optimize-autoloader
# echo '** Build assets **'
# npm install --prefer-offline --no-audit
# npm run build
echo '** Link storage **'
$PHP_BINARY artisan storage:link
echo '** Cache application **'
$PHP_BINARY artisan config:cache
$PHP_BINARY artisan route:cache
$PHP_BINARY artisan view:cache
$PHP_BINARY artisan event:cache
# echo '** Run migrations **'
# $PHP_BINARY artisan migrate --force`

	if !zeroDowntime {
		installScript += "\necho '** Leave maintenance mode **'\n$PHP_BINARY artisan up"
	}

	defaults := map[string]interface{}{
		"shared_directories": []string{"storage"},
		"shared_files":       []string{".env"},
		"writeable_directories": []string{
			"bootstrap/cache",
			"storage",
			"storage/app",
			"storage/app/public",
			"storage/framework",
			"storage/framework/cache",
			"storage/framework/sessions",
			"storage/framework/views",
			"storage/logs",
		},
	}

	if zeroDowntime {
		defaults["hook_before_updating_repository"] = ""
		defaults["hook_after_updating_repository"] = ""
		defaults["hook_before_making_current"] = installScript
		defaults["hook_after_making_current"] = ""
	} else {
		defaults["hook_before_updating_repository"] = "echo '** Enter maintenance mode **'\n$PHP_BINARY artisan down"
		defaults["hook_after_updating_repository"] = installScript
		defaults["hook_before_making_current"] = ""
		defaults["hook_after_making_current"] = ""
	}

	return defaults
}

func (s SiteType) staticDefaults(zeroDowntime bool) map[string]interface{} {
	script := `# echo '** Build assets **'
# npm install --prefer-offline --no-audit
# npm run build`

	if zeroDowntime {
		return map[string]interface{}{
			"hook_before_making_current": script,
		}
	}

	return map[string]interface{}{
		"hook_after_updating_repository": script,
	}
}

func (s SiteType) wordpressDefaults() map[string]interface{} {
	return map[string]interface{}{
		"type":                            SiteTypeWordpress,
		"tls_setting":                     TLSSettingAuto,
		"web_folder":                      "/",
		"zero_downtime_deployment":        false,
		"source_control_repositories_id":  nil,
		"repository_branch":               "main",
		"shared_directories":              []string{},
		"shared_files":                    []string{},
		"writeable_directories":           []string{},
		"hook_before_updating_repository": "",
		"hook_after_updating_repository":  "",
		"hook_before_making_current":      "",
		"hook_after_making_current":       "",
	}
}

func (s SiteType) phpmyadminDefaults() map[string]interface{} {
	return map[string]interface{}{
		"type":                            SiteTypePhpMyAdmin,
		"tls_setting":                     TLSSettingAuto,
		"web_folder":                      "/",
		"zero_downtime_deployment":        false,
		"source_control_repositories_id":  nil,
		"repository_branch":               "main",
		"shared_directories":              []string{},
		"shared_files":                    []string{},
		"writeable_directories":           []string{},
		"hook_before_updating_repository": "",
		"hook_after_updating_repository":  "",
		"hook_before_making_current":      "",
		"hook_after_making_current":       "",
	}
}

// IsLaravel returns true if this is a Laravel site type
func (s SiteType) IsLaravel() bool {
	return s == SiteTypeLaravel
}

// IsPHP returns true if this is a PHP-based site type
func (s SiteType) IsPHP() bool {
	return s.IsLaravel() || s == SiteTypeWordpress || s == SiteTypePhpMyAdmin
}

// IsStatic returns true if this is a static site type
func (s SiteType) IsStatic() bool {
	return s == SiteTypeStatic
}

// SupportsZeroDowntime returns true if this site type supports zero-downtime deployments
func (s SiteType) SupportsZeroDowntime() bool {
	return s.IsLaravel() || s == SiteTypeStatic
}

// SupportsQueue returns true if this site type supports queue workers
func (s SiteType) SupportsQueue() bool {
	return s.IsLaravel()
}

// SupportsScheduler returns true if this site type supports the task scheduler
func (s SiteType) SupportsScheduler() bool {
	return s.IsLaravel()
}

// SupportsHorizon returns true if this site type supports Laravel Horizon
func (s SiteType) SupportsHorizon() bool {
	return s.IsLaravel()
}

// SupportsMigrations returns true if this site type supports database migrations
func (s SiteType) SupportsMigrations() bool {
	return s.IsLaravel()
}

// ParseSiteType parses a string into a SiteType
func ParseSiteType(s string) (SiteType, error) {
	st := SiteType(s)
	if !st.IsValid() {
		return "", fmt.Errorf("invalid site type: %s", s)
	}

	return st, nil
}

// AllSiteTypes returns all valid site types
func AllSiteTypes() []SiteType {
	return allSiteTypes
}

// =============================================================================
// SiteStatus
// =============================================================================

// SiteStatus represents the installation status of a site
type SiteStatus string

const (
	SiteStatusPending      SiteStatus = "pending"
	SiteStatusInstalling   SiteStatus = "installing"
	SiteStatusActive       SiteStatus = "active"
	SiteStatusFailed       SiteStatus = "failed"
	SiteStatusUninstalling SiteStatus = "uninstalling"
)

var allSiteStatuses = []SiteStatus{
	SiteStatusPending, SiteStatusInstalling, SiteStatusActive, SiteStatusFailed, SiteStatusUninstalling,
}

func (s SiteStatus) String() string {
	return string(s)
}

func (s SiteStatus) IsValid() bool {
	return enumtypes.IsValid(s, allSiteStatuses...)
}

func (s *SiteStatus) Scan(value interface{}) error {
	return enumtypes.Scan(s, value)
}

func (s SiteStatus) Value() (driver.Value, error) {
	return enumtypes.Value(s)
}

// =============================================================================
// DeploymentStatus
// =============================================================================

// DeploymentStatus represents the status of a deployment
type DeploymentStatus string

const (
	DeploymentStatusPending    DeploymentStatus = "pending"
	DeploymentStatusQueued     DeploymentStatus = "queued"
	DeploymentStatusInstalling DeploymentStatus = "installing"
	DeploymentStatusFinished   DeploymentStatus = "finished"
	DeploymentStatusFailed     DeploymentStatus = "failed"
	DeploymentStatusTimeout    DeploymentStatus = "timeout"
)

var allDeploymentStatuses = []DeploymentStatus{
	DeploymentStatusPending,
	DeploymentStatusQueued,
	DeploymentStatusInstalling,
	DeploymentStatusFinished,
	DeploymentStatusFailed,
	DeploymentStatusTimeout,
}

var deploymentStatusLabels = map[DeploymentStatus]string{
	DeploymentStatusPending:    "Pending",
	DeploymentStatusQueued:     "Queued",
	DeploymentStatusInstalling: "Installing",
	DeploymentStatusFinished:   "Finished",
	DeploymentStatusFailed:     "Failed",
	DeploymentStatusTimeout:    "Timeout",
}

func (d DeploymentStatus) String() string {
	return string(d)
}

func (d DeploymentStatus) Label() string {
	return enumtypes.Label(d, deploymentStatusLabels, string(d))
}

func (d DeploymentStatus) IsValid() bool {
	return enumtypes.IsValid(d, allDeploymentStatuses...)
}

func (d DeploymentStatus) IsActive() bool {
	return d == DeploymentStatusPending || d == DeploymentStatusInstalling
}

func (d DeploymentStatus) IsComplete() bool {
	return d == DeploymentStatusFinished || d == DeploymentStatusFailed || d == DeploymentStatusTimeout
}

func (d *DeploymentStatus) Scan(value interface{}) error {
	return enumtypes.Scan(d, value)
}

func (d DeploymentStatus) Value() (driver.Value, error) {
	return enumtypes.Value(d)
}

// AllDeploymentStatuses returns all valid deployment statuses
func AllDeploymentStatuses() []DeploymentStatus {
	return allDeploymentStatuses
}

// =============================================================================
// TLSSetting
// =============================================================================

// TLSSetting represents the TLS/SSL configuration for a site
type TLSSetting string

const (
	TLSSettingAuto     TLSSetting = "auto"
	TLSSettingCustom   TLSSetting = "custom"
	TLSSettingInternal TLSSetting = "internal"
	TLSSettingOff      TLSSetting = "off"
)

var allTLSSettings = []TLSSetting{TLSSettingAuto, TLSSettingCustom, TLSSettingInternal, TLSSettingOff}

var tlsSettingLabels = map[TLSSetting]string{
	TLSSettingAuto:     "Auto",
	TLSSettingCustom:   "Custom",
	TLSSettingInternal: "Internal",
	TLSSettingOff:      "Off",
}

func (t TLSSetting) String() string {
	return string(t)
}

func (t TLSSetting) Label() string {
	return enumtypes.Label(t, tlsSettingLabels, string(t))
}

func (t TLSSetting) IsValid() bool {
	return enumtypes.IsValid(t, allTLSSettings...)
}

func (t TLSSetting) IsEnabled() bool {
	return t != TLSSettingOff
}

func (t TLSSetting) GetPort() int {
	if t == TLSSettingOff {
		return 80
	}

	return 443
}

func (t TLSSetting) GetProtocol() string {
	if t == TLSSettingOff {
		return "http"
	}

	return "https"
}

func (t *TLSSetting) Scan(value interface{}) error {
	return enumtypes.Scan(t, value)
}

func (t TLSSetting) Value() (driver.Value, error) {
	return enumtypes.Value(t)
}

// AllTLSSettings returns all valid TLS settings
func AllTLSSettings() []TLSSetting {
	return allTLSSettings
}

// =============================================================================
// RedirectMode
// =============================================================================

// RedirectMode represents the type of HTTP redirect
type RedirectMode int

const (
	RedirectModePermanent RedirectMode = 1
	RedirectModeTemporary RedirectMode = 2
)

var allRedirectModes = []RedirectMode{RedirectModePermanent, RedirectModeTemporary}

var redirectModeLabels = map[RedirectMode]string{
	RedirectModePermanent: "Permanent",
	RedirectModeTemporary: "Temporary",
}

func (r RedirectMode) StatusCode() int {
	switch r {
	case RedirectModePermanent:
		return 301
	case RedirectModeTemporary:
		return 302
	default:
		return 302
	}
}

func (r RedirectMode) Label() string {
	return enumtypes.Label(r, redirectModeLabels, "Unknown")
}

func (r RedirectMode) IsValid() bool {
	return enumtypes.IsValid(r, allRedirectModes...)
}

func (r *RedirectMode) Scan(value interface{}) error {
	return enumtypes.ScanInt(r, value)
}

func (r RedirectMode) Value() (driver.Value, error) {
	return enumtypes.ValueInt(r)
}

// =============================================================================
// CommandStatus
// =============================================================================

// CommandStatus represents the status of a command execution
type CommandStatus string

const (
	CommandStatusPending  CommandStatus = "pending"
	CommandStatusRunning  CommandStatus = "running"
	CommandStatusFinished CommandStatus = "finished"
	CommandStatusFailed   CommandStatus = "failed"
	CommandStatusTimeout  CommandStatus = "timeout"
)

var allCommandStatuses = []CommandStatus{
	CommandStatusPending, CommandStatusRunning, CommandStatusFinished, CommandStatusFailed, CommandStatusTimeout,
}

func (c CommandStatus) String() string {
	return string(c)
}

func (c CommandStatus) IsValid() bool {
	return enumtypes.IsValid(c, allCommandStatuses...)
}

func (c *CommandStatus) Scan(value interface{}) error {
	return enumtypes.Scan(c, value)
}

func (c CommandStatus) Value() (driver.Value, error) {
	return enumtypes.Value(c)
}

// =============================================================================
// QueueStatus
// =============================================================================

// QueueStatus represents the installation status of a queue worker
type QueueStatus string

const (
	QueueStatusPending      QueueStatus = "pending"
	QueueStatusInstalling   QueueStatus = "installing"
	QueueStatusActive       QueueStatus = "active"
	QueueStatusFailed       QueueStatus = "failed"
	QueueStatusUninstalling QueueStatus = "uninstalling"
)

var allQueueStatuses = []QueueStatus{
	QueueStatusPending, QueueStatusInstalling, QueueStatusActive, QueueStatusFailed, QueueStatusUninstalling,
}

func (q QueueStatus) String() string {
	return string(q)
}

func (q QueueStatus) IsValid() bool {
	return enumtypes.IsValid(q, allQueueStatuses...)
}

func (q *QueueStatus) Scan(value interface{}) error {
	return enumtypes.Scan(q, value)
}

func (q QueueStatus) Value() (driver.Value, error) {
	return enumtypes.Value(q)
}

// =============================================================================
// LaravelFeature
// =============================================================================

// LaravelFeature represents a Laravel feature that can be enabled/disabled
type LaravelFeature string

const (
	LaravelFeatureScheduler LaravelFeature = "scheduler"
	LaravelFeatureQueue     LaravelFeature = "queue"
	LaravelFeatureHorizon   LaravelFeature = "horizon"
	LaravelFeatureInertia   LaravelFeature = "inertia"
	LaravelFeatureOctane    LaravelFeature = "octane"
	LaravelFeatureReverb    LaravelFeature = "reverb"
)

var allLaravelFeatures = []LaravelFeature{
	LaravelFeatureScheduler,
	LaravelFeatureQueue,
	LaravelFeatureHorizon,
	LaravelFeatureInertia,
	LaravelFeatureOctane,
	LaravelFeatureReverb,
}

var laravelFeatureLabels = map[LaravelFeature]string{
	LaravelFeatureScheduler: "Task Scheduler",
	LaravelFeatureQueue:     "Queue Workers",
	LaravelFeatureHorizon:   "Horizon",
	LaravelFeatureInertia:   "Inertia SSR",
	LaravelFeatureOctane:    "Octane",
	LaravelFeatureReverb:    "Reverb",
}

var laravelFeatureDescriptions = map[LaravelFeature]string{
	LaravelFeatureScheduler: "Run scheduled tasks using Laravel's task scheduler",
	LaravelFeatureQueue:     "Process queued jobs in the background",
	LaravelFeatureHorizon:   "Monitor and manage Laravel queues with Horizon",
	LaravelFeatureInertia:   "Enable server-side rendering for Inertia.js",
	LaravelFeatureOctane:    "Supercharge your application with Octane",
	LaravelFeatureReverb:    "Real-time WebSocket broadcasting with Reverb",
}

func (f LaravelFeature) String() string {
	return string(f)
}

func (f LaravelFeature) Label() string {
	return enumtypes.Label(f, laravelFeatureLabels, string(f))
}

func (f LaravelFeature) Description() string {
	return enumtypes.Label(f, laravelFeatureDescriptions, "")
}

func (f LaravelFeature) IsValid() bool {
	return enumtypes.IsValid(f, allLaravelFeatures...)
}

// ConflictsWith returns features that conflict with this feature
func (f LaravelFeature) ConflictsWith() []LaravelFeature {
	switch f {
	case LaravelFeatureQueue:
		return []LaravelFeature{LaravelFeatureHorizon}
	case LaravelFeatureHorizon:
		return []LaravelFeature{LaravelFeatureQueue}
	default:
		return nil
	}
}

// AllLaravelFeatures returns all available Laravel features
func AllLaravelFeatures() []LaravelFeature {
	return allLaravelFeatures
}

// =============================================================================
// CertificateType
// =============================================================================

// CertificateType represents the type of SSL certificate
type CertificateType string

const (
	CertificateTypeAuto   CertificateType = "auto"
	CertificateTypeCustom CertificateType = "custom"
)

var allCertificateTypes = []CertificateType{CertificateTypeAuto, CertificateTypeCustom}

func (c CertificateType) String() string {
	return string(c)
}

func (c CertificateType) IsValid() bool {
	return enumtypes.IsValid(c, allCertificateTypes...)
}

func (c *CertificateType) Scan(value interface{}) error {
	return enumtypes.Scan(c, value)
}

func (c CertificateType) Value() (driver.Value, error) {
	return enumtypes.Value(c)
}

// =============================================================================
// PhpVersion
// =============================================================================

// PhpVersion represents a PHP version for a site
type PhpVersion string

const (
	PhpVersion56 PhpVersion = "php56"
	PhpVersion70 PhpVersion = "php70"
	PhpVersion71 PhpVersion = "php71"
	PhpVersion72 PhpVersion = "php72"
	PhpVersion73 PhpVersion = "php73"
	PhpVersion74 PhpVersion = "php74"
	PhpVersion80 PhpVersion = "php80"
	PhpVersion81 PhpVersion = "php81"
	PhpVersion82 PhpVersion = "php82"
	PhpVersion83 PhpVersion = "php83"
	PhpVersion84 PhpVersion = "php84"
)

// allPhpVersions is the canonical list (newest first to match the AllPhpVersions
// accessor's existing ordering, which is consumed by some UI dropdowns).
var allPhpVersions = []PhpVersion{
	PhpVersion84, PhpVersion83, PhpVersion82, PhpVersion81, PhpVersion80,
	PhpVersion74, PhpVersion73, PhpVersion72, PhpVersion71, PhpVersion70, PhpVersion56,
}

var phpVersionLabels = map[PhpVersion]string{
	PhpVersion56: "PHP 5.6",
	PhpVersion70: "PHP 7.0",
	PhpVersion71: "PHP 7.1",
	PhpVersion72: "PHP 7.2",
	PhpVersion73: "PHP 7.3",
	PhpVersion74: "PHP 7.4",
	PhpVersion80: "PHP 8.0",
	PhpVersion81: "PHP 8.1",
	PhpVersion82: "PHP 8.2",
	PhpVersion83: "PHP 8.3",
	PhpVersion84: "PHP 8.4",
}

func (p PhpVersion) String() string {
	return string(p)
}

func (p PhpVersion) Label() string {
	return enumtypes.Label(p, phpVersionLabels, string(p))
}

func (p PhpVersion) IsValid() bool {
	return enumtypes.IsValid(p, allPhpVersions...)
}

// GetVersion returns the version string (e.g., "8.3")
func (p PhpVersion) GetVersion() string {
	versions := map[PhpVersion]string{
		PhpVersion56: "5.6",
		PhpVersion70: "7.0",
		PhpVersion71: "7.1",
		PhpVersion72: "7.2",
		PhpVersion73: "7.3",
		PhpVersion74: "7.4",
		PhpVersion80: "8.0",
		PhpVersion81: "8.1",
		PhpVersion82: "8.2",
		PhpVersion83: "8.3",
		PhpVersion84: "8.4",
	}
	if v, ok := versions[p]; ok {
		return v
	}
	return ""
}

// BinaryPath returns the PHP binary path (e.g., "php8.3")
func (p PhpVersion) BinaryPath() string {
	if !p.IsValid() {
		return "php"
	}
	return "php" + p.GetVersion()
}

// FPMServiceName returns the PHP-FPM service name (e.g., "php8.3-fpm")
func (p PhpVersion) FPMServiceName() string {
	if !p.IsValid() {
		return ""
	}
	return "php" + p.GetVersion() + "-fpm"
}

// SocketPath returns the PHP-FPM socket path (e.g., "/run/php/php8.3-fpm.sock")
func (p PhpVersion) SocketPath() string {
	if !p.IsValid() {
		return ""
	}
	return "/run/php/php" + p.GetVersion() + "-fpm.sock"
}

// GetPhpMyAdminVersion returns the correct phpMyAdmin version for this PHP version
func (p PhpVersion) GetPhpMyAdminVersion() string {
	switch p {
	case PhpVersion56, PhpVersion70:
		return "4.9.11"
	case PhpVersion71:
		return "5.1.4"
	default:
		return "latest"
	}
}

// GetPhpMyAdminDownloadURL returns the download URL for the correct phpMyAdmin version
func (p PhpVersion) GetPhpMyAdminDownloadURL() string {
	version := p.GetPhpMyAdminVersion()
	if version == "latest" {
		return "https://www.phpmyadmin.net/downloads/phpMyAdmin-latest-all-languages.tar.gz"
	}

	return fmt.Sprintf("https://files.phpmyadmin.net/phpMyAdmin/%s/phpMyAdmin-%s-all-languages.tar.gz", version, version)
}

func (p *PhpVersion) Scan(value interface{}) error {
	return enumtypes.Scan(p, value)
}

func (p PhpVersion) Value() (driver.Value, error) {
	return enumtypes.Value(p)
}

// AllPhpVersions returns all supported PHP versions (newest first)
func AllPhpVersions() []PhpVersion {
	return allPhpVersions
}

// ParsePhpVersion parses a string into a PhpVersion
func ParsePhpVersion(s string) (PhpVersion, error) {
	p := PhpVersion(s)
	if !p.IsValid() {
		return "", fmt.Errorf("invalid PHP version: %s", s)
	}
	return p, nil
}
