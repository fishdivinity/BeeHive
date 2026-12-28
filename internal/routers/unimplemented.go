package routers

import "strings"

// pendingGroup 登记一组尚未实现的契约端点。
//
// 按前缀成组登记，而不是逐条列出 150 个端点：逐条只会变成噪音，而前缀同样能保证
// "没有端点被悄悄遗忘"——匹配不到任何组的端点会让启动自检失败。
// 整组实现完之后不清掉这条登记，同样会让启动失败。
type pendingGroup struct {
	Name     string
	Why      string
	Prefixes []string
}

func (g pendingGroup) covers(id string) bool {
	for _, prefix := range g.Prefixes {
		if strings.HasPrefix(id, prefix) {
			return true
		}
	}
	return false
}

// 全部契约端点已实现；新增未实现端点分组时在这里登记。
var pendingGroups = []pendingGroup{}

// pendingEndpointGroup 返回端点所属的未实现分组名称；已实现或未登记时返回空串。
func pendingEndpointGroup(id string) string {
	for _, group := range pendingGroups {
		if group.covers(id) {
			return group.Name
		}
	}
	return ""
}
