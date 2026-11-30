# 纯工具 V2 实施计划

用户已确认按V2开发，并指定coco-CR独立review和测试，缺陷返回trae修复。固定方案10b4a39，代码基线ccff748。writing-plans技能此前已确认本机缺失，本计划按批准方案直接编写。

1. task：保留模型和旧实现，公开照片读写返回410；禁止photo目标与旧任务全部PATCH，加条件写保护；数字payload白名单和DTO裁剪；停止旧任务提醒。
2. notify/main：消费者TaskVisibility接口注入，发送/红点/升级前检查数字任务可执行性及成员关系，操作故障保持可重试。
3. ingest：本次SaveFinal成功才删图/发终态通知；补成功/CAS/DB错误/恢复执行检查。
4. miniapp：移出report/timeline页面，移除拍照入口和模板，隐藏分享；旧任务仅管理归档、无伪计时类型，保留数字纠错/导出、OCR、加入和角色链路。
5. 回归：Go全量test/vet/build、真实MySQL/Redis6/7及race，16页四件套/官方编译/页面行为/入口与异常状态。无迁移，无trace/S6新页面。
6. 提供精确提交和测试资源给coco-CR做独立review与测试，修复其问题并复验。不自动推送或部署。
