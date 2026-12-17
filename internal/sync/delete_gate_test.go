package sync

import "testing"

func TestDeleteGateBlocksAllUnsafeCases(t *testing.T) {
	base := DeleteGateInput{MirrorDelete: true, Complete: true, PrevCount: 20, CurCount: 20}
	cases := []struct {
		name string
		in   DeleteGateInput
		want bool
	}{
		{"镜像关闭", DeleteGateInput{MirrorDelete: false, Complete: true}, false},
		{"本轮扫描不完整", DeleteGateInput{MirrorDelete: true, Complete: false}, false},
		{"根目录消失", DeleteGateInput{MirrorDelete: true, Complete: true, RootGone: true}, false},
		{"内核队列溢出", DeleteGateInput{MirrorDelete: true, Complete: true, Overflow: true}, false},
		{"重连/启动后的第一轮", DeleteGateInput{MirrorDelete: true, Complete: true, FirstRound: true}, false},
		// 完整扫描后根目录存在但内容为空：属于合法删空，不能硬拒绝，
		// 由阈值臂挂起等待确认（详见 TestDeleteGateCompleteEmptyDirNeedsConfirm）。
		{"完整空扫描达到阈值", DeleteGateInput{MirrorDelete: true, Complete: true, CountKnown: true, PrevCount: 5, CurCount: 0, PendingCount: 5}, false},
		{"正常小批量", base, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := EvaluateDeleteGate(c.in).Allowed; got != c.want {
				t.Fatalf("Allowed = %v want %v", got, c.want)
			}
		})
	}
}

// 小集合也必须被阈值保护：5 个条目删 3 个就要挂起等确认。
func TestDeleteGateThresholdCoversSmallSets(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, CountKnown: true, PrevCount: 5, CurCount: 5, PendingCount: 3})
	if got.Allowed {
		t.Fatal("删 5 个里的 3 个必须先确认")
	}
	if !got.NeedsConfirm {
		t.Fatalf("应为待确认而不是硬拒绝，得到 %+v", got)
	}
}

// 阈值之下的删除必须放行，否则 mirror_delete 形同虚设。
func TestDeleteGateAllowsSmallDelete(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, PrevCount: 100, CurCount: 100, PendingCount: 1})
	if !got.Allowed || got.NeedsConfirm {
		t.Fatalf("1/100 应直接放行，得到 %+v", got)
	}
}

// 事件路径上没有分母：CountKnown 留 false，PrevCount 是零值。
// 相对阈值不得在此触发，否则 n*2 >= 0 对任意 n>=1 都成立，
// 每次删除都会被要求确认，mirror_delete 形同虚设。
func TestDeleteGateEventPathHasNoRelativeThreshold(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, PendingCount: 3})
	if !got.Allowed || got.NeedsConfirm {
		t.Fatalf("事件路径无分母时不应按相对阈值挂起，得到 %+v", got)
	}
}

// 事件路径仍受绝对数量 10 兜底（没有分母可用）。
func TestDeleteGateEventPathAbsoluteFallback(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, PendingCount: 10})
	if got.Allowed || !got.NeedsConfirm {
		t.Fatalf("事件路径待删 10 个应挂起确认，得到 %+v", got)
	}
}

// M6：目录从 N 个文件删到 0 时，完整扫描确认根目录仍存在只是为空 ⇒ 这是合法
// 删空，不能被“疑似掉线”硬拒绝（否则最后一个文件永远删不掉、也没有确认入口），
// 而应由阈值臂挂起等待用户确认。疑似掉线由 RootGone / 扫描不完整硬拒绝覆盖。
func TestDeleteGateCompleteEmptyDirNeedsConfirm(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, CountKnown: true, PrevCount: 5, CurCount: 0, PendingCount: 5})
	if got.Allowed {
		t.Fatalf("完整空扫描待删 5 个不能直接放行，得到 %+v", got)
	}
	if !got.NeedsConfirm {
		t.Fatalf("完整空扫描应挂起等待确认而不是硬拒绝，得到 %+v", got)
	}
}

// 事件路径 CountKnown=false 时同样不能因 CurCount 零值触发“远端为空”硬拒绝。
func TestDeleteGateEmptyRemoteDoesNotHardDenyWithoutKnownCounts(t *testing.T) {
	got := EvaluateDeleteGate(DeleteGateInput{MirrorDelete: true, Complete: true, PrevCount: 5, CurCount: 0, PendingCount: 0})
	if !got.Allowed {
		t.Fatalf("调用方未声明计数真实时不得触发空远端硬拒绝，得到 %+v", got)
	}
}
