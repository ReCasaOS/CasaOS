/*
 * @Author: LinkLeong link@icewhale.com
 * @Date: 2022-05-26 14:21:57
 * @LastEditors: LinkLeong
 * @LastEditTime: 2022-06-02 11:14:15
 * @FilePath: /CasaOS/model/notify/file.go
 * @Description:
 * @Website: https://www.casaos.io
 * Copyright (c) 2022 by icewhale, All Rights Reserved.
 */
package notify

type File struct {
	Finished       bool   `json:"finished"`
	ProcessedSize  int64  `json:"processed_size"`
	ProcessingPath string `json:"processing_path"`
	Status         string `json:"status"`
	TotalSize      int64  `json:"total_size"`
	Id             string `json:"id"`
	To             string `json:"to"`
	Type           string `json:"type"`
	Error          string `json:"error,omitempty"`   // a short code when the task stopped on an error (Status FAILED)
	ItemsDone      int    `json:"items_done"`        // the items of the task done so far (CasaOS#335)
	ItemsTotal     int    `json:"items_total"`       // all its items: what was selected, each folder one item
	Skipped        int    `json:"skipped,omitempty"` // entries an extraction left out (links, devices, names leading out)
}
