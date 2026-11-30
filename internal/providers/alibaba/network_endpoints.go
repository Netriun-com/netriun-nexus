// SPDX-License-Identifier: AGPL-3.0-only

package alibaba

import "strings"

// Active public endpoints from the official lists, checked 2026-11-29:
// https://www.alibabacloud.com/help/en/slb/application-load-balancer/developer-reference/api-alb-2020-06-16-endpoint
// https://www.alibabacloud.com/help/en/slb/classic-load-balancer/developer-reference/api-slb-2014-05-15-endpoint
// Closed/decommissioned entries are excluded. Keep this snapshot current when
// Alibaba publishes new regions. Absence skips only that LB product, never VPC
// or ECS. A transport/API failure at a listed endpoint is still a failed region.
var loadBalancerEndpoints = func() map[string]map[string]string {
	out := map[string]map[string]string{"slb": {}, "alb": {}}
	common := strings.Fields(`cn-zhongwei cn-wulanchabu cn-beijing cn-zhengzhou-jva cn-qingdao cn-wuhan-lr cn-shanghai cn-hongkong cn-heyuan cn-zhangjiakou cn-shenzhen ap-northeast-2 ap-northeast-1 cn-chengdu cn-guangzhou ap-southeast-1 ap-southeast-3 ap-southeast-5 ap-southeast-6 ap-southeast-7 cn-hangzhou ap-southeast-8 us-east-1 us-southeast-1 sa-east-1 eu-west-1 eu-west-2 us-west-1 eu-central-1 na-south-1 me-east-1 me-central-1 cn-heyuan-acdr-1 cn-shenzhen-finance-1 cn-beijing-finance-1 cn-shanghai-finance-1 cn-wulanchabu-gic-1 cn-hangzhou-finance`)
	for product, regions := range out {
		for _, region := range common {
			regions[region] = product + "." + region + ".aliyuncs.com"
		}
		regions["cn-hangzhou-finance"] = product + ".cn-hangzhou.aliyuncs.com"
	}
	out["slb"]["cn-hangzhou"] = "slb.aliyuncs.com"
	out["slb"]["cn-hangzhou-finance"] = "slb.aliyuncs.com"
	out["slb"]["cn-huhehaote"] = "slb.cn-huhehaote.aliyuncs.com"
	out["slb"]["eu-west-3"] = "slb.eu-west-3.aliyuncs.com"
	out["alb"]["cn-north-2-gov-1"] = "alb.cn-north-2-gov-1.aliyuncs.com"
	return out
}()
