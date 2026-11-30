package feishu

import (
	"context"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/fastclaw-ai/weclaw/internal/securefile"
	"github.com/fastclaw-ai/weclaw/platform"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	"github.com/larksuite/oapi-sdk-go/v3/channel/normalize"
	"github.com/larksuite/oapi-sdk-go/v3/channel/types"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

var htmlTagPattern = regexp.MustCompile(`<[^>]+>`)
var repeatedNewlinePattern = regexp.MustCompile(`\n{2,}`)

const maxFeishuResourceBytes int64 = 32 * 1024 * 1024

type boundedFeishuHTTPClient struct {
	client   *http.Client
	maxBytes int64
}

func newBoundedFeishuHTTPClient(timeout time.Duration) *boundedFeishuHTTPClient {
	return &boundedFeishuHTTPClient{
		client:   &http.Client{Timeout: timeout},
		maxBytes: maxFeishuResourceBytes,
	}
}

func (c *boundedFeishuHTTPClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil || resp == nil || req == nil || req.URL == nil {
		return resp, err
	}
	if !isFeishuMessageResourceRequest(req) || resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return resp, nil
	}
	limit := c.maxBytes
	if limit <= 0 {
		limit = maxFeishuResourceBytes
	}
	if resp.ContentLength > limit {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return nil, permanentResourceDownloadError{
			message: fmt.Sprintf("feishu resource exceeds %d MiB", limit/(1024*1024)),
			cause:   errFeishuResourceTooLarge,
		}
	}
	if resp.Body != nil {
		resp.Body = &boundedResourceReadCloser{rc: resp.Body, remaining: limit, limit: limit}
	}
	return resp, nil
}

func isFeishuMessageResourceRequest(req *http.Request) bool {
	if req.Method != http.MethodGet {
		return false
	}
	path := req.URL.Path
	return strings.Contains(path, "/im/v1/messages/") && strings.Contains(path, "/resources/")
}

type boundedResourceReadCloser struct {
	rc        io.ReadCloser
	remaining int64
	limit     int64
}

func (b *boundedResourceReadCloser) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, permanentResourceDownloadError{
				message: fmt.Sprintf("feishu resource exceeds %d MiB", b.limit/(1024*1024)),
				cause:   errFeishuResourceTooLarge,
			}
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	chunk := p
	if int64(len(chunk)) > b.remaining {
		chunk = p[:int(b.remaining)]
	}
	n, err := b.rc.Read(chunk)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedResourceReadCloser) Close() error {
	return b.rc.Close()
}

// resourceDownloader 抽象飞书资源下载，便于单元测试替换 SDK 调用。
type resourceDownloader interface {
	DownloadResource(ctx context.Context, messageID string, resource types.Resource) (platform.Attachment, error)
}

type sdkResourceDownloader struct {
	client *lark.Client
	appID  string
}

// newSDKResourceDownloader 创建基于飞书 REST client 的资源下载器。
func newSDKResourceDownloader(client *lark.Client, appID string) resourceDownloader {
	return &sdkResourceDownloader{client: client, appID: appID}
}

// DownloadResource 下载飞书消息资源并转换为统一附件模型。
func (d *sdkResourceDownloader) DownloadResource(ctx context.Context, messageID string, resource types.Resource) (platform.Attachment, error) {
	resourceType := feishuResourceType(resource.Type)
	req := larkim.NewGetMessageResourceReqBuilder().
		MessageId(messageID).
		FileKey(resource.FileKey).
		Type(resourceType).
		Build()
	resp, err := d.client.Im.MessageResource.Get(ctx, req)
	if err != nil {
		return platform.Attachment{}, err
	}
	if !resp.Success() {
		return platform.Attachment{}, newFeishuResourceAPIError(d.appID, resource.FileKey, resp.Code, resp.Msg)
	}
	target, _, err := writeFeishuResourceFile(filepath.Join(os.TempDir(), "weclaw-feishu"), resp.File)
	if err != nil {
		return platform.Attachment{}, err
	}
	return platform.Attachment{
		Kind:     attachmentKindForResource(resource.Type),
		Path:     target,
		FileName: firstNonEmpty(resource.FileName, resp.FileName, filepath.Base(target)),
		SourceID: resource.FileKey,
		Metadata: map[string]string{"resource_type": resource.Type, "temporary": "true"},
	}, nil
}

func writeFeishuResourceFile(dir string, reader io.Reader) (string, int64, error) {
	if reader == nil {
		return "", 0, fmt.Errorf("feishu resource has no content")
	}
	if err := securefile.EnsureDir(dir); err != nil {
		return "", 0, fmt.Errorf("secure feishu attachment directory: %w", err)
	}
	file, err := os.CreateTemp(dir, ".attachment-*.tmp")
	if err != nil {
		return "", 0, fmt.Errorf("create feishu attachment: %w", err)
	}
	path := file.Name()
	keep := false
	defer func() {
		_ = file.Close()
		if !keep {
			_ = os.Remove(path)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return "", 0, fmt.Errorf("chmod feishu attachment: %w", err)
	}
	written, err := io.Copy(file, io.LimitReader(reader, maxFeishuResourceBytes+1))
	if err != nil {
		return "", 0, fmt.Errorf("write feishu attachment: %w", err)
	}
	if written > maxFeishuResourceBytes {
		return "", written, permanentResourceDownloadError{
			message: fmt.Sprintf("feishu resource exceeds %d MiB", maxFeishuResourceBytes/(1024*1024)),
			cause:   errFeishuResourceTooLarge,
		}
	}
	if err := file.Close(); err != nil {
		return "", 0, fmt.Errorf("close feishu attachment: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", 0, fmt.Errorf("inspect feishu attachment: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm() != 0o600 || info.Size() != written {
		return "", 0, fmt.Errorf("feishu attachment failed regular-file validation")
	}
	keep = true
	return path, written, nil
}

func (a *Adapter) toIncomingFromMessage(ctx context.Context, event *larkim.P2MessageReceiveV1) (platform.IncomingMessage, bool) {
	incoming, resources, reservation, ok := a.toIncomingEnvelopeFromMessage(event)
	if !ok {
		return platform.IncomingMessage{}, false
	}
	if err := a.attachMessageResources(ctx, &incoming, resources); err != nil {
		newTemporaryAttachmentCleanup(incoming.Attachments)()
		reservation.release()
		return platform.IncomingMessage{}, false
	}
	owned, err := reservation.complete()
	if err != nil || !owned {
		newTemporaryAttachmentCleanup(incoming.Attachments)()
		return platform.IncomingMessage{}, false
	}
	if incomingMessageEmpty(incoming) {
		return platform.IncomingMessage{}, false
	}
	return incoming, true
}

// toIncomingEnvelopeFromMessage 只解析文本、身份和资源描述，不下载附件。
func (a *Adapter) toIncomingEnvelopeFromMessage(event *larkim.P2MessageReceiveV1) (platform.IncomingMessage, []types.Resource, feishuDedupReservation, bool) {
	normalized := normalize.ParseMessage(event)
	if normalized == nil || normalized.UserID == "" || normalized.MessageID == "" {
		return platform.IncomingMessage{}, nil, feishuDedupReservation{}, false
	}
	scope := ExtractFeishuSessionScope(event)
	scope.AccountID = a.creds.AppID
	scope.IsMentioned = isMentionedBot(event, a.creds.AppID, a.currentBotOpenID())
	if isFeishuGroupChat(scope.ChatType) {
		log.Printf("[feishu] group mention check: account=%s mentioned=%t mention_count=%d", a.creds.AppID, scope.IsMentioned, len(feishuMessageMentions(event)))
	}
	if shouldIgnoreFeishuGroup(scope, a.session) {
		log.Printf("[feishu] ignored group message without bot mention: account=%s chat=%s message=%s mention_count=%d", a.creds.AppID, scope.ChatID, scope.MessageID, len(feishuMessageMentions(event)))
		return platform.IncomingMessage{}, nil, feishuDedupReservation{}, false
	}
	reservation, duplicate := a.deduper.reserve(event, scope)
	if duplicate {
		log.Printf("[feishu] ignored duplicate message event")
		return platform.IncomingMessage{}, nil, feishuDedupReservation{}, false
	}
	text, resources := feishuMessageTextAndResources(event, normalized)
	sessionKey := BuildFeishuSessionKey(scope)
	isGroup := isFeishuGroupChat(scope.ChatType)
	metadata := map[string]string{
		"raw_content_type":       normalized.RawContentType,
		"original_user_id":       normalized.UserID,
		"feishu_chat_type":       scope.ChatType,
		feishuMentionMetadataKey: fmt.Sprintf("%t", scope.IsMentioned),
	}
	addMetadataIfNotEmpty(metadata, "feishu_open_id", scope.SenderOpenID)
	addMetadataIfNotEmpty(metadata, "feishu_user_id", scope.SenderUserID)
	addMetadataIfNotEmpty(metadata, "feishu_union_id", scope.SenderUnionID)
	incoming := platform.IncomingMessage{
		Platform:     platform.PlatformFeishu,
		AccountID:    a.creds.AppID,
		UserID:       normalized.UserID,
		UserAliases:  feishuUserAliases(scope),
		ChatID:       normalized.ChatID,
		Route:        platform.SessionRoute{Key: sessionKey, IsGroup: isGroup},
		MessageID:    normalized.MessageID,
		ContextToken: normalized.MessageID,
		Text:         text,
		Metadata:     metadata,
	}
	return incoming, resources, reservation, true
}

func feishuMessageTextAndResources(event *larkim.P2MessageReceiveV1, normalized *types.NormalizedMessage) (string, []types.Resource) {
	text := cleanFeishuText(normalized.Content)
	resources := append([]types.Resource(nil), normalized.Resources...)
	if normalized.RawContentType == "post" {
		postText, postResources := parseFeishuPostContent(rawMessageContent(event))
		if postText != "" && (text == "" || text == "[rich text message]") {
			text = postText
		}
		text = stripFeishuResourceMarkers(text)
		resources = mergeFeishuResources(resources, postResources)
	}
	if normalized.RawContentType == "image" || normalized.RawContentType == "file" || normalized.RawContentType == "audio" || normalized.RawContentType == "media" {
		text = ""
	}
	return text, resources
}

func (a *Adapter) attachMessageResources(ctx context.Context, incoming *platform.IncomingMessage, resources []types.Resource) error {
	for _, resource := range resources {
		attachment, err := a.downloader.DownloadResource(ctx, incoming.MessageID, resource)
		if err != nil {
			return err
		}
		incoming.Attachments = append(incoming.Attachments, attachment)
	}
	return nil
}

func incomingMessageEmpty(incoming platform.IncomingMessage) bool {
	return strings.TrimSpace(incoming.Text) == "" && len(incoming.Attachments) == 0
}

// addMetadataIfNotEmpty 只记录飞书真实返回的非空身份字段。
func addMetadataIfNotEmpty(metadata map[string]string, key string, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	metadata[key] = value
}

// feishuUserAliases 返回飞书访问控制可用的稳定身份别名。
func feishuUserAliases(scope FeishuSessionScope) []string {
	aliases := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	addFeishuAlias(&aliases, seen, scope.SenderOpenID)
	addFeishuAlias(&aliases, seen, scope.SenderUserID)
	addFeishuAlias(&aliases, seen, scope.SenderUnionID)
	return aliases
}

// addFeishuAlias 去重追加飞书身份，避免同一身份重复参与匹配。
func addFeishuAlias(aliases *[]string, seen map[string]bool, value string) {
	value = strings.TrimSpace(value)
	if value == "" || seen[value] {
		return
	}
	seen[value] = true
	*aliases = append(*aliases, value)
}

// shouldIgnoreFeishuGroup 按配置决定群聊消息是否需要 @bot 才进入 agent。
func shouldIgnoreFeishuGroup(scope FeishuSessionScope, options FeishuSessionOptions) bool {
	if !isFeishuGroupChat(scope.ChatType) {
		return false
	}
	return options.RequireMentionInGroup && !scope.IsMentioned
}

// cleanFeishuText 清理飞书文本中的轻量 HTML 标记，同时保留普通空格。
func cleanFeishuText(text string) string {
	text = strings.ReplaceAll(text, "&nbsp;", " ")
	text = strings.ReplaceAll(text, "<br>", "\n")
	text = strings.ReplaceAll(text, "<br/>", "\n")
	text = strings.ReplaceAll(text, "<br />", "\n")
	text = strings.ReplaceAll(text, "</p>", "\n")
	text = strings.ReplaceAll(text, "<p>", "")
	text = html.UnescapeString(text)
	text = htmlTagPattern.ReplaceAllString(text, "")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	text = strings.TrimSpace(strings.Join(lines, "\n"))
	return repeatedNewlinePattern.ReplaceAllString(text, "\n")
}

// feishuResourceType 将 SDK normalize 资源类型映射为消息资源下载接口参数。
func feishuResourceType(resourceType string) string {
	if resourceType == "image" {
		return "image"
	}
	return "file"
}

// attachmentKindForResource 将飞书资源类型映射为统一附件类型。
func attachmentKindForResource(resourceType string) platform.AttachmentKind {
	switch resourceType {
	case "image":
		return platform.AttachmentImage
	case "audio":
		return platform.AttachmentAudio
	case "video", "media":
		return platform.AttachmentVideo
	default:
		return platform.AttachmentFile
	}
}

// firstNonEmpty 返回第一个非空字符串。
func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}
