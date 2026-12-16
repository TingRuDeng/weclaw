package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"text/tabwriter"
	"time"

	"github.com/TingRuDeng/weclaw/config"
	"github.com/TingRuDeng/weclaw/mobile"
	"github.com/mdp/qrterminal/v3"
	"github.com/spf13/cobra"
)

var mobileCmd = &cobra.Command{
	Use:   "mobile",
	Short: "管理手机控制面配对与设备",
}

var mobilePairCmd = &cobra.Command{
	Use:   "pair",
	Short: "生成一次性手机配对二维码与短码",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("加载配置失败: %w", err)
		}
		var offer mobile.PairOffer
		if err := callMobileAdminAPI(cmd.Context(), cfg, http.MethodPost, "/api/mobile/pair", nil, &offer); err != nil {
			return err
		}
		qrterminal.GenerateWithConfig(offer.QRURL, qrterminal.Config{
			Level:          qrterminal.L,
			Writer:         os.Stdout,
			HalfBlocks:     true,
			BlackChar:      qrterminal.BLACK_BLACK,
			WhiteBlackChar: qrterminal.WHITE_BLACK,
			WhiteChar:      qrterminal.WHITE_WHITE,
			BlackWhiteChar: qrterminal.BLACK_WHITE,
			QuietZone:      1,
		})
		fmt.Printf("\n配对短码: %s\n", offer.Code)
		fmt.Printf("过期时间: %s\n", offer.ExpiresAt)
		fmt.Printf("二维码链接: %s\n", offer.QRURL)
		return nil
	},
}

var mobileDevicesCmd = &cobra.Command{
	Use:   "devices",
	Short: "列出已配对设备",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("加载配置失败: %w", err)
		}
		var response struct {
			Devices []mobile.Device `json:"devices"`
		}
		if err := callMobileAdminAPI(cmd.Context(), cfg, http.MethodGet, "/api/mobile/devices", nil, &response); err != nil {
			return err
		}
		writer := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(writer, "ID\tNAME\tCLIENT\tPLATFORM\tCREATED\tEXPIRES\tLAST_USED\tREVOKED")
		for _, device := range response.Devices {
			fmt.Fprintf(writer, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
				device.ID, device.Name, device.ClientType, device.Platform,
				device.CreatedAt, device.ExpiresAt, device.LastUsedAt, device.RevokedAt)
		}
		return writer.Flush()
	},
}

var mobileRevokeCmd = &cobra.Command{
	Use:   "revoke <device-id>",
	Short: "吊销指定手机设备并断开其 SSE 连接",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := config.Load()
		if err != nil {
			return fmt.Errorf("加载配置失败: %w", err)
		}
		path := "/api/mobile/devices/" + url.PathEscape(args[0])
		if err := callMobileAdminAPI(cmd.Context(), cfg, http.MethodDelete, path, nil, nil); err != nil {
			return err
		}
		fmt.Printf("已吊销设备: %s\n", args[0])
		return nil
	},
}

func init() {
	rootCmd.AddCommand(mobileCmd)
	mobileCmd.AddCommand(mobilePairCmd, mobileDevicesCmd, mobileRevokeCmd)
}

func callMobileAdminAPI(ctx context.Context, cfg *config.Config, method string, path string, payload any, target any) error {
	endpoint, err := runtimeAPIURL(cfg.APIAddr, path)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(callCtx, method, endpoint, body)
	if err != nil {
		return err
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if token := cfg.APIToken; token != "" {
		request.Header.Set("X-WeClaw-Token", token)
	}
	response, err := codexAccountHTTPClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var apiErr struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if err := decoder.Decode(&apiErr); err != nil {
			return fmt.Errorf("手机控制 API 返回 HTTP %d", response.StatusCode)
		}
		message := apiErr.Message
		if message == "" {
			message = apiErr.Code
		}
		return errors.New(message)
	}
	if target == nil {
		return nil
	}
	return decoder.Decode(target)
}
