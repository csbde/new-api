package operation_setting

import (
	"fmt"
	"math"
	"strconv"

	"github.com/QuantumNous/new-api/setting/config"
)

const (
	DefaultFallbackModelRatio = 2.5
	MaxFallbackModelRatio     = 1000000.0
)

type QuotaSetting struct {
	EnableFreeModelPreConsume bool    `json:"enable_free_model_pre_consume"` // 是否对免费模型启用预消耗
	TrustQuotaUSD             float64 `json:"trust_quota_usd"`               // 钱包免预扣门槛，0 表示禁用
	PreConsumeMultiplier      float64 `json:"pre_consume_multiplier"`        // 预计输入费用的预扣倍率，仅影响预留
	FallbackModelRatio        float64 `json:"fallback_model_ratio"`          // 未配置价格模型的兜底倍率
}

// 默认配置
var quotaSetting = QuotaSetting{
	EnableFreeModelPreConsume: true,
	TrustQuotaUSD:             10,
	PreConsumeMultiplier:      1,
	FallbackModelRatio:        DefaultFallbackModelRatio,
}

func init() {
	// 注册到全局配置管理器
	config.GlobalConfig.Register("quota_setting", &quotaSetting)
}

func GetQuotaSetting() *QuotaSetting {
	return &quotaSetting
}

// GetFallbackModelRatio returns the configured fallback model ratio for unset models,
// guarding against invalid runtime values.
func GetFallbackModelRatio() float64 {
	ratio := quotaSetting.FallbackModelRatio
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 || ratio > MaxFallbackModelRatio {
		return DefaultFallbackModelRatio
	}
	return ratio
}

// ValidateQuotaOption validates reservation and fallback pricing settings before they are persisted.
func ValidateQuotaOption(key, value string) error {
	if key != "quota_setting.trust_quota_usd" &&
		key != "quota_setting.pre_consume_multiplier" &&
		key != "quota_setting.fallback_model_ratio" {
		return nil
	}
	number, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) || number < 0 {
		return fmt.Errorf("%s must be a finite non-negative number", key)
	}
	if key == "quota_setting.pre_consume_multiplier" && number == 0 {
		return fmt.Errorf("%s must be greater than zero", key)
	}
	if key == "quota_setting.fallback_model_ratio" && number > MaxFallbackModelRatio {
		return fmt.Errorf("%s must be less than or equal to %.0f", key, MaxFallbackModelRatio)
	}
	return nil
}

// InputPreConsumeMultiplier rejects invalid runtime settings as well as invalid saves.
func InputPreConsumeMultiplier() (float64, error) {
	multiplier := quotaSetting.PreConsumeMultiplier
	if multiplier <= 0 || math.IsNaN(multiplier) || math.IsInf(multiplier, 0) {
		return 0, fmt.Errorf("pre-consume multiplier must be a finite number greater than zero")
	}
	return multiplier, nil
}
